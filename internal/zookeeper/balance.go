package zookeeper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"Zookeeper/internal/broker"
	"Zookeeper/internal/metrics"

	log "github.com/sirupsen/logrus"
)

// rebalanceOnce moves one key from the slowest healthy broker to the fastest one, but only when the slowest
// latency exceeds scale_factor times the fastest. Leader only.
func (z *Zookeeper) rebalanceOnce(ctx context.Context) {
	healthy := z.healthyBrokers()
	if len(healthy) < 2 {
		return
	}
	fast, slow := healthy[0], healthy[0]
	for _, b := range healthy {
		if b.Latency() < fast.Latency() {
			fast = b
		}
		if b.Latency() > slow.Latency() {
			slow = b
		}
	}
	if fast.Name == slow.Name {
		return
	}
	if slow.Latency() <= fast.Latency()*time.Duration(z.cfg.ScaleFactor) {
		return
	}

	key, found, err := z.pickMovableKey(ctx, slow.Name, fast.Name)
	if err != nil {
		log.WithError(err).Warn("rebalance: could not pick a key")
		return
	}
	if !found {
		return
	}
	log.WithFields(log.Fields{"key": key, "from": slow.Name, "to": fast.Name}).Info("rebalancing key")
	if err := z.ImportExport(ctx, slow, fast, key); err != nil {
		log.WithFields(log.Fields{"key": key, "from": slow.Name, "to": fast.Name}).
			WithError(err).Warn("rebalance did not complete")
		return
	}
	metrics.RebalanceTotal.Inc()
}

// pickMovableKey returns a random key on from that is not already on to.
func (z *Zookeeper) pickMovableKey(ctx context.Context, from, to string) (string, bool, error) {
	var key string
	err := z.db.QueryRowContext(ctx,
		`SELECT q1.queue FROM queues q1
		 WHERE q1.broker = $1
		   AND NOT EXISTS (SELECT 1 FROM queues q2 WHERE q2.queue = q1.queue AND q2.broker = $2)
		 ORDER BY random() LIMIT 1`,
		from, to).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return key, true, nil
}

// ImportExport moves key from source to target in this order:
//
//  1. Export from source (read-only).
//  2. Import into target.
//  3. Flip the placement row source -> target in a transaction.
//  4. Only after the commit, delete the source copy.
//
// If anything fails before the placement has moved, the target copy is removed and the source is left
// intact. The key lock and the advisory lock are held through steps 1 to 3, so pushes to the key wait.
func (z *Zookeeper) ImportExport(ctx context.Context, source, target *broker.Client, key string) error {
	copied := false // target may hold a copy that must be removed if the move fails
	err := z.withKey(ctx, key, func(tx *sql.Tx) error {
		var isMaster bool
		err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(is_master, false) FROM queues WHERE queue = $1 AND broker = $2",
			key, source.Name).Scan(&isMaster)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("key %s is not on %s", key, source.Name)
		}
		if err != nil {
			return err
		}
		var onTarget int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM queues WHERE queue = $1 AND broker = $2",
			key, target.Name).Scan(&onTarget); err != nil {
			return err
		}
		if onTarget > 0 {
			return fmt.Errorf("key %s is already on %s", key, target.Name)
		}

		values, err := source.Export(ctx, key)
		if err != nil {
			return fmt.Errorf("export from %s: %w", source.Name, err)
		}

		copied = true
		if err := target.Import(ctx, key, isMaster, values); err != nil {
			if broker.IsStatus(err, http.StatusConflict) {
				// The target already holds its own copy. That copy is not ours to delete.
				copied = false
			}
			return fmt.Errorf("import to %s: %w", target.Name, err)
		}

		res, err := tx.ExecContext(ctx,
			"UPDATE queues SET broker = $1 WHERE queue = $2 AND broker = $3", target.Name, key, source.Name)
		if err != nil {
			return fmt.Errorf("update placement: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("placement of %s changed during move", key)
		}
		return nil
	})

	if err != nil {
		// The commit may have applied even though an error came back, so check the placement table before
		// deciding which copies to keep.
		onTarget, checkErr := z.rowExists(ctx, key, target.Name)
		if checkErr != nil {
			// Ownership of both copies is unknown. Demote and record them. The repair loop reads the placement
			// table later: a copy that is still placed keeps its master flag, any other copy is removed.
			z.quarantineUnknown(key, source, target, copied)
			return fmt.Errorf("%w (placement check failed; copies queued for repair)", err)
		}
		if !onTarget {
			if copied {
				z.deleteCopies(key, []*broker.Client{target})
			}
			return err
		}
		log.WithFields(log.Fields{"key": key, "to": target.Name}).WithError(err).
			Warn("commit reported an error but placement moved; completing move")
	}

	// The placement has moved, so the source copy is an orphan. removeCopy deletes it or, failing that, demotes it.
	if err := z.removeCopy(key, source); err != nil {
		return fmt.Errorf("move of %s is committed but the source copy on %s may still be a master: %w",
			key, source.Name, err)
	}
	return nil
}

// rowExists reports whether the placement table has a row for key on brokerName.
func (z *Zookeeper) rowExists(ctx context.Context, key, brokerName string) (bool, error) {
	var n int
	if err := z.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM queues WHERE queue = $1 AND broker = $2", key, brokerName).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// repairOnce runs on the leader. It resyncs queued replicas from their master, then restores any key that has
// fewer copies than replica (for example after a failover).
func (z *Zookeeper) repairOnce(ctx context.Context) {
	z.drainStaleCopies(ctx)

	repairs, err := z.pendingRepairs(ctx)
	if err != nil {
		log.WithError(err).Warn("repair: could not read queue")
	}
	for _, r := range repairs {
		b := z.byName[r.brokerName]
		if b == nil || !b.Healthy() {
			continue
		}
		if err := z.resyncReplica(ctx, r.key, b); err != nil {
			log.WithFields(log.Fields{"key": r.key, "broker": r.brokerName}).WithError(err).
				Warn("replica resync failed; will retry")
		}
	}

	keys, err := z.underReplicated(ctx)
	if err != nil {
		log.WithError(err).Warn("replication check: could not list keys")
		return
	}
	for _, k := range keys {
		if err := z.restoreReplication(ctx, k); err != nil {
			log.WithField("key", k).WithError(err).Warn("could not restore replication factor; will retry")
		}
	}
}

// repairItem is one row of replica_repairs.
type repairItem struct {
	key        string
	brokerName string
}

// pendingRepairs lists replica_repairs rows. Rows are read fully before any repair work starts.
func (z *Zookeeper) pendingRepairs(ctx context.Context) ([]repairItem, error) {
	rows, err := z.db.QueryContext(ctx, "SELECT queue, broker FROM replica_repairs ORDER BY queue, broker")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []repairItem
	for rows.Next() {
		var it repairItem
		if err := rows.Scan(&it.key, &it.brokerName); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// underReplicated lists keys with fewer placement rows than replica.
func (z *Zookeeper) underReplicated(ctx context.Context) ([]string, error) {
	rows, err := z.db.QueryContext(ctx,
		"SELECT queue FROM queues GROUP BY queue HAVING COUNT(*) < $1", z.replica)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// resyncReplica rebuilds one replica from the master: export, delete the replica copy, import, then clear the
// repair entry. If the replica is no longer in the placement table, only the repair entry is removed.
func (z *Zookeeper) resyncReplica(ctx context.Context, key string, replica *broker.Client) error {
	return z.withKey(ctx, key, func(tx *sql.Tx) error {
		p, err := z.loadPlacement(ctx, tx, key)
		if err != nil {
			return err
		}
		if !isReplicaOf(p, replica.Name) {
			_, err := tx.ExecContext(ctx,
				"DELETE FROM replica_repairs WHERE queue = $1 AND broker = $2", key, replica.Name)
			return err
		}
		if p.master == nil || !p.master.Healthy() {
			return errMasterUnavailable
		}
		values, err := p.master.Export(ctx, key)
		if err != nil {
			return fmt.Errorf("export from %s: %w", p.master.Name, err)
		}
		if err := replica.DeleteKey(ctx, key); err != nil {
			return fmt.Errorf("clear replica on %s: %w", replica.Name, err)
		}
		if err := replica.Import(ctx, key, false, values); err != nil {
			return fmt.Errorf("import replica to %s: %w", replica.Name, err)
		}
		_, err = tx.ExecContext(ctx,
			"DELETE FROM replica_repairs WHERE queue = $1 AND broker = $2", key, replica.Name)
		return err
	})
}

// isReplicaOf reports whether the placement lists name as a replica.
func isReplicaOf(p *keyPlacement, name string) bool {
	for _, r := range p.replicas {
		if r.Name == name {
			return true
		}
	}
	return false
}

// restoreReplication adds replicas on healthy brokers that do not hold key yet, until the key has replica
// copies or no candidate is left. The new copies are exported from the master. Copies that were imported
// but not committed are removed again.
func (z *Zookeeper) restoreReplication(ctx context.Context, key string) error {
	var imported []*broker.Client
	err := z.withKey(ctx, key, func(tx *sql.Tx) error {
		p, err := z.loadPlacement(ctx, tx, key)
		if err != nil {
			return err
		}
		if p.master == nil || !p.master.Healthy() {
			return errMasterUnavailable
		}
		need := z.replica - 1 - len(p.replicas)
		if need <= 0 {
			return nil
		}

		taken := map[string]bool{p.master.Name: true}
		for _, r := range p.replicas {
			taken[r.Name] = true
		}
		var free []*broker.Client
		for _, b := range z.healthyBrokers() {
			if !taken[b.Name] {
				free = append(free, b)
			}
		}
		free = sortByLatency(free)

		values, err := p.master.Export(ctx, key)
		if err != nil {
			return fmt.Errorf("export from %s: %w", p.master.Name, err)
		}
		added := 0
		for _, c := range free {
			if added == need {
				break
			}
			if err := c.Import(ctx, key, false, values); err != nil {
				log.WithFields(log.Fields{"key": key, "broker": c.Name}).WithError(err).
					Warn("could not place replica on broker; trying the next one")
				continue
			}
			imported = append(imported, c)
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO queues (queue, broker, is_master) VALUES ($1, $2, false) ON CONFLICT DO NOTHING",
				key, c.Name); err != nil {
				return fmt.Errorf("record replica on %s: %w", c.Name, err)
			}
			added++
		}
		if added < need {
			log.WithFields(log.Fields{"key": key, "added": added, "missing": need - added}).
				Warn("key is still under-replicated; not enough healthy brokers")
		}
		return nil
	})
	if err != nil {
		z.deleteCopies(key, imported)
		return err
	}
	return nil
}

// RecoverFromFailure handles a broker that went down. Every key the dead broker holds is handled on its own, under
// the key lock, with placement read inside that lock. For a key whose master was on dead, the best up-to-date healthy
// replica is promoted (most depth, falling back to lowest latency). Then dead's placement and repair rows for the key
// are removed. A key that cannot be promoted keeps its dead row and is retried on the next call; it does not block the
// other keys. The returned error joins one entry per failed key, each naming the key.
//
// It is idempotent and resumes from the placement table. Leader only.
func (z *Zookeeper) RecoverFromFailure(ctx context.Context, dead *broker.Client) error {
	log.WithField("broker", dead.Name).Warn("recovering from broker failure")

	keys, err := z.keysTouching(ctx, dead.Name)
	if err != nil {
		return fmt.Errorf("list keys of %s: %w", dead.Name, err)
	}
	depths := z.collectDepths(ctx)
	promoted, err := recoverKeys(keys, func(key string) (bool, error) {
		ok, err := z.recoverKey(ctx, key, dead, depths)
		if err != nil {
			return false, err
		}
		if rerr := z.restoreReplication(ctx, key); rerr != nil {
			log.WithField("key", key).WithError(rerr).Warn("replication not restored after failover; will retry")
		}
		return ok, nil
	})
	if err != nil {
		log.WithField("broker", dead.Name).WithError(err).Warn("failover incomplete for some keys; retrying on next check")
		return err
	}
	if len(keys) > 0 {
		metrics.FailoverTotal.Inc()
		log.WithFields(log.Fields{"broker": dead.Name, "keys_promoted": promoted, "keys_affected": len(keys)}).
			Info("failover complete")
	}
	return nil
}

// recoverKeys runs step for every key and keeps going after a failure. It returns how many keys step reported as
// promoted, and every failure joined, each wrapped with its key.
func recoverKeys(keys []string, step func(key string) (bool, error)) (int, error) {
	var errs []error
	promoted := 0
	for _, key := range keys {
		ok, err := step(key)
		if err != nil {
			errs = append(errs, fmt.Errorf("failover of %s: %w", key, err))
			continue
		}
		if ok {
			promoted++
		}
	}
	return promoted, errors.Join(errs...)
}

// recoverKey removes dead from the placement of key under the key lock. When dead holds the master, the replica chosen
// by choosePromotion is promoted first. If no replica can be promoted, nothing is changed and the error is returned.
// It reports whether a master was promoted.
func (z *Zookeeper) recoverKey(ctx context.Context, key string, dead *broker.Client, depths map[string]map[string]int64) (bool, error) {
	promoted := false
	err := z.withKey(ctx, key, func(tx *sql.Tx) error {
		p, err := z.loadPlacement(ctx, tx, key)
		if err != nil {
			return err
		}
		if p.master != nil && p.master.Name == dead.Name {
			chosen, err := choosePromotion(key, p, depths)
			if err != nil {
				return err
			}
			if err := chosen.SetMaster(ctx, key, true); err != nil {
				return fmt.Errorf("set master on %s: %w", chosen.Name, err)
			}
			// The partial unique index allows one master per key, so dead's master row goes first.
			if _, err := tx.ExecContext(ctx,
				"DELETE FROM queues WHERE queue = $1 AND broker = $2", key, dead.Name); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE queues SET is_master = true WHERE queue = $1 AND broker = $2", key, chosen.Name); err != nil {
				return err
			}
			promoted = true
		}
		// These deletes only match rows that still name dead, and they run under the key lock.
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM queues WHERE queue = $1 AND broker = $2", key, dead.Name); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			"DELETE FROM replica_repairs WHERE queue = $1 AND broker = $2", key, dead.Name)
		return err
	})
	if err != nil {
		return false, err
	}
	if promoted {
		log.WithFields(log.Fields{"key": key, "broker": dead.Name}).Info("promoted replica to master")
	}
	return promoted, nil
}

// keysTouching returns the keys that have a placement row or a repair row on brokerName.
func (z *Zookeeper) keysTouching(ctx context.Context, brokerName string) ([]string, error) {
	rows, err := z.db.QueryContext(ctx,
		`SELECT queue FROM queues WHERE broker = $1
		 UNION
		 SELECT queue FROM replica_repairs WHERE broker = $1
		 ORDER BY 1`, brokerName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// collectDepths asks every healthy broker for its key list, to rank replicas by depth. A broker that fails is
// left out and its replicas fall back to latency order.
func (z *Zookeeper) collectDepths(ctx context.Context) map[string]map[string]int64 {
	out := make(map[string]map[string]int64)
	for _, b := range z.healthyBrokers() {
		keys, err := b.ListKeys(ctx)
		if err != nil {
			log.WithField("broker", b.Name).WithError(err).Warn("could not list keys for failover ranking")
			continue
		}
		m := make(map[string]int64, len(keys))
		for _, k := range keys {
			m[k.Key] = k.Depth
		}
		out[b.Name] = m
	}
	return out
}

// choosePromotion picks the replica of key that becomes master. A replica with a pending repair missed writes, so it
// is stale and is never chosen: promoting it would lose those messages. If no healthy, up-to-date replica is left, it
// returns an error and the key must not be promoted.
func choosePromotion(key string, p *keyPlacement, depths map[string]map[string]int64) (*broker.Client, error) {
	fresh := make([]*broker.Client, 0, len(p.replicas))
	for _, r := range p.replicas {
		if !p.stale[r.Name] {
			fresh = append(fresh, r)
		}
	}
	chosen := pickReplica(key, fresh, depths)
	if chosen == nil {
		return nil, fmt.Errorf("no healthy up-to-date replica for %s (%d replicas, all stale or unhealthy)",
			key, len(p.replicas))
	}
	return chosen, nil
}

// pickReplica chooses among the healthy replicas: the one with the largest depth of key, ties going to the
// lower latency. If no depth is known, it takes the lowest-latency one.
func pickReplica(key string, replicas []*broker.Client, depths map[string]map[string]int64) *broker.Client {
	ranked := sortByLatency(replicas)
	if len(ranked) == 0 {
		return nil
	}
	var best *broker.Client
	var bestDepth int64 = -1
	for _, r := range ranked {
		d, ok := depths[r.Name][key]
		if ok && d > bestDepth {
			best, bestDepth = r, d
		}
	}
	if best == nil {
		return ranked[0]
	}
	return best
}

// rejoinSlack is the number of keys a rejoined broker may hold beyond twice the recorded count before cleanup refuses.
const rejoinSlack = 10

// CleanupRejoined runs when a broker comes back. It removes copies the broker still holds for keys the placement
// table no longer assigns to it. It does nothing unless allow_rejoin_cleanup is set. It also refuses, logs an error and
// deletes nothing when the placement table does not look right for this broker (see planRejoinCleanup). A key placed
// meanwhile is re-checked under the lock, so a concurrent assignment is never deleted. Leader only.
func (z *Zookeeper) CleanupRejoined(ctx context.Context, b *broker.Client) error {
	if !z.cfg.AllowRejoinCleanup {
		log.WithField("broker", b.Name).Warn("rejoin cleanup is disabled (allow_rejoin_cleanup is false); " +
			"copies this broker still holds are not removed")
		return nil
	}
	onBroker, err := b.ListKeys(ctx)
	if err != nil {
		return err
	}
	recorded, err := z.keysRecordedOn(ctx, b.Name)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(onBroker))
	for _, k := range onBroker {
		keys = append(keys, k.Key)
	}
	stale, err := planRejoinCleanup(keys, recorded)
	if err != nil {
		log.WithField("broker", b.Name).WithError(err).Error("rejoin cleanup refused; no copies were removed")
		return nil
	}

	removed, failed := 0, 0
	for _, key := range stale {
		if err := z.removeStaleCopy(ctx, key, b); err != nil {
			failed++
			log.WithFields(log.Fields{"key": key, "broker": b.Name}).WithError(err).Warn("could not remove stale copy")
			continue
		}
		removed++
	}
	if removed > 0 {
		log.WithFields(log.Fields{"broker": b.Name, "removed": removed}).Info("removed stale copies from rejoined broker")
	}
	if failed > 0 {
		return fmt.Errorf("%d stale copies on %s could not be removed", failed, b.Name)
	}
	return nil
}

// planRejoinCleanup returns the keys a rejoined broker holds that the placement table does not record for it. It
// refuses with an error when the placement looks empty or wrong: the broker holds keys but none are recorded for it,
// or it holds more than 2*recorded+rejoinSlack keys. A refusal deletes nothing.
func planRejoinCleanup(onBroker []string, recorded map[string]bool) ([]string, error) {
	if len(onBroker) == 0 {
		return nil, nil
	}
	if len(recorded) == 0 {
		return nil, fmt.Errorf("placement records no keys for this broker but it holds %d; "+
			"the placement table may be empty or restored from an old backup", len(onBroker))
	}
	if limit := 2*len(recorded) + rejoinSlack; len(onBroker) > limit {
		return nil, fmt.Errorf("broker holds %d keys but placement records %d (limit %d)",
			len(onBroker), len(recorded), limit)
	}
	var stale []string
	for _, k := range onBroker {
		if !recorded[k] {
			stale = append(stale, k)
		}
	}
	return stale, nil
}

// removeStaleCopy deletes key from b, unless the placement table now assigns key to b.
func (z *Zookeeper) removeStaleCopy(ctx context.Context, key string, b *broker.Client) error {
	return z.withKey(ctx, key, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM queues WHERE queue = $1 AND broker = $2", key, b.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		return b.DeleteKey(ctx, key)
	})
}

// keysRecordedOn returns the set of keys the placement table assigns to brokerName.
func (z *Zookeeper) keysRecordedOn(ctx context.Context, brokerName string) (map[string]bool, error) {
	rows, err := z.db.QueryContext(ctx, "SELECT queue FROM queues WHERE broker = $1", brokerName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// deleteAttempts is how many times a copy delete is tried before the copy is demoted and queued for removal.
const deleteAttempts = 3

// deleteBackoff is the wait before the second attempt. Each later attempt waits one step longer.
var deleteBackoff = 200 * time.Millisecond

// brokerCall runs one broker request with the broker request timeout. It does not use the caller's context,
// because copy cleanup must finish even when the request that caused it has been cancelled.
func (z *Zookeeper) brokerCall(fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), z.cfg.BrokerRequestTimeout)
	defer cancel()
	return fn(ctx)
}

// deleteWithRetry deletes key from b, trying deleteAttempts times with a growing backoff.
func (z *Zookeeper) deleteWithRetry(key string, b *broker.Client) error {
	var err error
	for attempt := 1; attempt <= deleteAttempts; attempt++ {
		if attempt > 1 {
			time.Sleep(deleteBackoff * time.Duration(attempt-1))
		}
		err = z.brokerCall(func(ctx context.Context) error { return b.DeleteKey(ctx, key) })
		if err == nil {
			return nil
		}
	}
	return err
}

// demoteCopy clears the master flag of the copy of key on b. It must succeed before the copy can be called safe.
func (z *Zookeeper) demoteCopy(key string, b *broker.Client) error {
	return z.brokerCall(func(ctx context.Context) error { return b.SetMaster(ctx, key, false) })
}

// recordStale writes (key, b) to stale_copies so the repair loop deletes the copy later.
func (z *Zookeeper) recordStale(key string, b *broker.Client) error {
	if z.db == nil {
		return errors.New("no placement database to record the stale copy")
	}
	ctx, cancel := context.WithTimeout(context.Background(), z.cfg.BrokerRequestTimeout)
	defer cancel()
	_, err := z.db.ExecContext(ctx,
		"INSERT INTO stale_copies (queue, broker) VALUES ($1, $2) ON CONFLICT DO NOTHING", key, b.Name)
	return err
}

// quarantine demotes the copy of key on b and records it in stale_copies. The record is written even when the
// demotion failed, so the repair loop retries both steps.
func (z *Zookeeper) quarantine(key string, b *broker.Client) error {
	if err := z.demoteCopy(key, b); err != nil {
		_ = z.recordStale(key, b)
		return fmt.Errorf("copy on %s could not be demoted (queued for retry): %w", b.Name, err)
	}
	if err := z.recordStale(key, b); err != nil {
		return fmt.Errorf("copy on %s demoted but not recorded: %w", b.Name, err)
	}
	return nil
}

// removeCopy deletes key from b. If the delete still fails after deleteAttempts, the copy is quarantined. It
// returns an error only when the copy could be neither deleted nor safely quarantined.
func (z *Zookeeper) removeCopy(key string, b *broker.Client) error {
	err := z.deleteWithRetry(key, b)
	if err == nil {
		return nil
	}
	log.WithFields(log.Fields{"key": key, "broker": b.Name}).WithError(err).
		Warn("copy delete failed after retries; demoting it and queuing it for removal")
	return z.quarantine(key, b)
}

// quarantineUnknown quarantines both copies of a move whose outcome could not be read from the placement table.
// The source copy is always included, because the move may have committed. The target copy is included only
// when this move created it.
func (z *Zookeeper) quarantineUnknown(key string, source, target *broker.Client, copied bool) {
	if err := z.quarantine(key, source); err != nil {
		log.WithFields(log.Fields{"key": key, "broker": source.Name}).WithError(err).Error("source copy not quarantined; manual check needed")
	}
	if copied {
		if err := z.quarantine(key, target); err != nil {
			log.WithFields(log.Fields{"key": key, "broker": target.Name}).WithError(err).Error("target copy not quarantined; manual check needed")
		}
	}
}

// drainStaleCopies works through stale_copies on the leader. See drainStale.
func (z *Zookeeper) drainStaleCopies(ctx context.Context) {
	rows, err := z.db.QueryContext(ctx, "SELECT queue, broker FROM stale_copies ORDER BY queue, broker")
	if err != nil {
		log.WithError(err).Warn("stale copies: could not read queue")
		return
	}
	var items []repairItem
	for rows.Next() {
		var it repairItem
		if err := rows.Scan(&it.key, &it.brokerName); err != nil {
			_ = rows.Close()
			log.WithError(err).Warn("stale copies: could not scan queue")
			return
		}
		items = append(items, it)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		log.WithError(err).Warn("stale copies: could not read queue")
		return
	}

	for _, it := range items {
		if err := z.drainStale(ctx, it.key, it.brokerName); err != nil {
			log.WithFields(log.Fields{"key": it.key, "broker": it.brokerName}).WithError(err).
				Warn("stale copy not removed yet; will retry")
		}
	}
}

// drainStale handles one stale_copies record under the key lock. Placement is read inside the lock. If the placement
// table assigns the copy to its broker, the copy is live: only its master flag is aligned with the placement. Any other
// copy is demoted and then deleted. The record is removed only after that succeeds.
func (z *Zookeeper) drainStale(ctx context.Context, key, brokerName string) error {
	b := z.byName[brokerName]
	if b == nil {
		return fmt.Errorf("broker %s is not configured", brokerName)
	}
	if !b.Healthy() {
		return fmt.Errorf("broker %s is unhealthy", brokerName)
	}
	return z.withKey(ctx, key, func(tx *sql.Tx) error {
		var isMaster bool
		err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(is_master, false) FROM queues WHERE queue = $1 AND broker = $2",
			key, brokerName).Scan(&isMaster)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := z.demoteCopy(key, b); err != nil {
				return fmt.Errorf("demote stale copy: %w", err)
			}
			if err := z.brokerCall(func(ctx context.Context) error { return b.DeleteKey(ctx, key) }); err != nil {
				return fmt.Errorf("delete stale copy: %w", err)
			}
		case err != nil:
			return err
		default:
			if err := z.brokerCall(func(ctx context.Context) error { return b.SetMaster(ctx, key, isMaster) }); err != nil {
				return fmt.Errorf("align master flag of live copy: %w", err)
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM stale_copies WHERE queue = $1 AND broker = $2", key, brokerName)
		return err
	})
}
