package zookeeper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"Zookeeper/internal/broker"
	"Zookeeper/internal/metrics"

	log "github.com/sirupsen/logrus"
)

var (
	// errInsufficientBrokers means fewer than replica brokers are healthy. Maps to 503.
	errInsufficientBrokers = errors.New("insufficient healthy brokers")
	// errMasterUnavailable means the key's master is missing or unhealthy. Maps to 503.
	errMasterUnavailable = errors.New("master broker unavailable")
	// errAssignRace means another writer created the master row first. The caller re-reads placement.
	errAssignRace = errors.New("key was assigned concurrently")
)

// execer is satisfied by *sql.DB and *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
}

// keyLocks serialises in-process work per key: writes, pop acks, rebalancing and repair.
type keyLocks struct {
	m sync.Map // key -> *sync.Mutex
}

// lock blocks until the key is free and returns the unlock function.
func (k *keyLocks) lock(key string) func() {
	v, _ := k.m.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// withKey runs fn inside a transaction while holding the in-process lock for key and the PostgreSQL
// transaction-level advisory lock for key. The advisory lock serialises the same key across Zookeeper
// instances. fn must not start its own transaction.
func (z *Zookeeper) withKey(ctx context.Context, key string, fn func(tx *sql.Tx) error) error {
	unlock := z.locks.lock(key)
	defer unlock()

	tx, err := z.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after a successful commit

	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
		return fmt.Errorf("lock key %s: %w", key, err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// checkQuorum requires at least replica healthy brokers before any write is attempted.
func (z *Zookeeper) checkQuorum() error {
	healthy := len(z.healthyBrokers())
	if healthy < z.replica {
		return fmt.Errorf("%w: %d healthy, need %d", errInsufficientBrokers, healthy, z.replica)
	}
	return nil
}

// write applies op to the master of key and then to each replica.
//
// The master is written first and defines the order. If the master write fails the whole write fails and
// nothing is reported as written. A replica write that fails (or a replica that is unhealthy) does not fail
// the request: the replica is queued in replica_repairs, the leader resyncs it, and
// zk_replica_divergence_total is incremented. A key with no placement yet is assigned first.
func (z *Zookeeper) write(ctx context.Context, key string, op func(context.Context, *broker.Client) error) error {
	if err := z.checkQuorum(); err != nil {
		return err
	}

	var created []*broker.Client
	err := z.withKey(ctx, key, func(tx *sql.Tx) error {
		p, err := z.loadPlacement(ctx, tx, key)
		if err != nil {
			return err
		}
		if !p.hasMaster {
			created, err = z.assignKey(ctx, tx, key)
			if err != nil && !errors.Is(err, errAssignRace) {
				return err
			}
			p, err = z.loadPlacement(ctx, tx, key)
			if err != nil {
				return err
			}
		}
		if p.master == nil || !p.master.Healthy() {
			return errMasterUnavailable
		}
		if err := op(ctx, p.master); err != nil {
			return fmt.Errorf("master %s: %w", p.master.Name, err)
		}
		for _, r := range p.replicas {
			if !r.Healthy() {
				z.markDivergent(ctx, tx, key, r, "replica unhealthy")
				continue
			}
			if err := op(ctx, r); err != nil {
				z.markDivergent(ctx, tx, key, r, err.Error())
			}
		}
		return nil
	})
	if err != nil {
		// The transaction did not commit, so copies created for this key must go too.
		z.deleteCopies(key, created)
	}
	return err
}

// assignKey places key on the lowest-latency healthy brokers: the first becomes master, the rest replicas.
// Copies are created on the brokers first, then the placement rows are inserted in the caller's transaction.
// Any failure removes the copies made so far. It returns the copies it created so the caller can remove them
// if its transaction later fails.
func (z *Zookeeper) assignKey(ctx context.Context, tx *sql.Tx, key string) ([]*broker.Client, error) {
	targets := z.GetFreeBrokers(z.replica)
	if len(targets) < z.replica {
		return nil, fmt.Errorf("%w: %d healthy, need %d", errInsufficientBrokers, len(targets), z.replica)
	}

	created := make([]*broker.Client, 0, len(targets))
	for i, b := range targets {
		if err := b.CreateKey(ctx, key, i == 0); err != nil {
			z.deleteCopies(key, created)
			return nil, fmt.Errorf("create key on %s: %w", b.Name, err)
		}
		created = append(created, b)
	}

	for i, b := range targets {
		res, err := tx.ExecContext(ctx,
			"INSERT INTO queues (queue, broker, is_master) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING",
			key, b.Name, i == 0)
		if err != nil {
			z.deleteCopies(key, created)
			return nil, fmt.Errorf("record placement on %s: %w", b.Name, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			z.deleteCopies(key, created)
			if i == 0 {
				// Nothing of ours is in the transaction yet, so the caller can re-read the winner's placement.
				return nil, errAssignRace
			}
			return nil, fmt.Errorf("placement conflict on %s", b.Name)
		}
	}
	return created, nil
}

// markDivergent queues key for repair on replica b. It runs inside the write transaction, so the repair
// entry commits together with the write that caused it.
func (z *Zookeeper) markDivergent(ctx context.Context, q execer, key string, b *broker.Client, reason string) {
	metrics.ReplicaDivergenceTotal.Inc()
	log.WithFields(log.Fields{"key": key, "broker": b.Name}).Warnf("replica diverged, queued for repair: %s", reason)
	if _, err := q.ExecContext(ctx,
		"INSERT INTO replica_repairs (queue, broker) VALUES ($1, $2) ON CONFLICT DO NOTHING",
		key, b.Name); err != nil {
		log.WithFields(log.Fields{"key": key, "broker": b.Name}).WithError(err).Error("could not queue replica repair")
	}
}

// deleteCopies removes key from the brokers in list. It rolls back copies created by a failed write or move. A copy
// that cannot be deleted is demoted and queued for removal (see removeCopy). Failures are logged.
func (z *Zookeeper) deleteCopies(key string, list []*broker.Client) {
	for _, b := range list {
		if err := z.removeCopy(key, b); err != nil {
			log.WithFields(log.Fields{"key": key, "broker": b.Name}).WithError(err).
				Error("rollback could not remove a copy; manual cleanup may be needed")
		}
	}
}
