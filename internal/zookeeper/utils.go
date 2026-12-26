package zookeeper

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"Zookeeper/internal/broker"

	log "github.com/sirupsen/logrus"
)

// queryer is satisfied by *sql.DB and *sql.Tx.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
}

// keyPlacement is where one key lives: its master (if any row says so) and its replicas.
type keyPlacement struct {
	hasMaster bool           // a master row exists in the queues table
	master    *broker.Client // nil when the master row names a broker that is not configured
	replicas  []*broker.Client
	// stale marks replicas with a pending replica_repairs row. They missed writes, so they must never be
	// promoted to master.
	stale map[string]bool
}

// loadPlacement reads every placement row of key in one query. Rows naming unconfigured brokers are skipped
// with a warning; nil brokers never reach callers.
func (z *Zookeeper) loadPlacement(ctx context.Context, q queryer, key string) (*keyPlacement, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT q.queue, q.broker, COALESCE(q.is_master, false),
		        EXISTS (SELECT 1 FROM replica_repairs rr WHERE rr.queue = q.queue AND rr.broker = q.broker)
		 FROM queues q WHERE q.queue = $1`, key)
	if err != nil {
		return nil, fmt.Errorf("load placement of %s: %w", key, err)
	}
	defer rows.Close()

	p := &keyPlacement{stale: make(map[string]bool)}
	for rows.Next() {
		var queue, brokerName string
		var isMaster, pendingRepair bool
		if err := rows.Scan(&queue, &brokerName, &isMaster, &pendingRepair); err != nil {
			return nil, fmt.Errorf("scan placement of %s: %w", key, err)
		}
		b := z.byName[brokerName]
		if isMaster {
			p.hasMaster = true
			p.master = b
			continue
		}
		if pendingRepair {
			p.stale[brokerName] = true
		}
		if b == nil {
			log.WithFields(log.Fields{"key": key, "broker": brokerName}).
				Warn("placement names a broker that is not configured; skipping replica")
			continue
		}
		p.replicas = append(p.replicas, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read placement of %s: %w", key, err)
	}
	return p, nil
}

// GetMasterBroker returns the master of key, or nil if the key has no master.
func (z *Zookeeper) GetMasterBroker(ctx context.Context, key string) (*broker.Client, error) {
	p, err := z.loadPlacement(ctx, z.db, key)
	if err != nil {
		return nil, err
	}
	return p.master, nil
}

// GetReplicaBrokers returns the replicas of key. Nil entries are never returned.
func (z *Zookeeper) GetReplicaBrokers(ctx context.Context, key string) ([]*broker.Client, error) {
	p, err := z.loadPlacement(ctx, z.db, key)
	if err != nil {
		return nil, err
	}
	return p.replicas, nil
}

// GetBrokers returns the master (when present) followed by the replicas of key, with nil entries skipped.
func (z *Zookeeper) GetBrokers(ctx context.Context, key string) ([]*broker.Client, error) {
	p, err := z.loadPlacement(ctx, z.db, key)
	if err != nil {
		return nil, err
	}
	out := make([]*broker.Client, 0, len(p.replicas)+1)
	if p.master != nil {
		out = append(out, p.master)
	}
	for _, r := range p.replicas {
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// candidate is a broker snapshot used for ranking. It is separate from *broker.Client so the ranking can be
// unit tested with fixed latencies.
type candidate struct {
	client  *broker.Client
	name    string
	healthy bool
	latency time.Duration
}

// snapshot captures health and latency of each non-nil broker.
func snapshot(list []*broker.Client) []candidate {
	out := make([]candidate, 0, len(list))
	for _, b := range list {
		if b == nil {
			continue
		}
		out = append(out, candidate{client: b, name: b.Name, healthy: b.Healthy(), latency: b.Latency()})
	}
	return out
}

// pickLowestLatency returns up to n healthy candidates, lowest latency first, ties broken by name.
// The result is deterministic for a given input.
func pickLowestLatency(cands []candidate, n int) []candidate {
	healthy := make([]candidate, 0, len(cands))
	for _, c := range cands {
		if c.healthy {
			healthy = append(healthy, c)
		}
	}
	sort.SliceStable(healthy, func(i, j int) bool {
		if healthy[i].latency != healthy[j].latency {
			return healthy[i].latency < healthy[j].latency
		}
		return healthy[i].name < healthy[j].name
	})
	if n < 0 {
		n = 0
	}
	if n > len(healthy) {
		n = len(healthy)
	}
	return healthy[:n]
}

// clientsOf maps candidates back to their clients.
func clientsOf(cands []candidate) []*broker.Client {
	out := make([]*broker.Client, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.client)
	}
	return out
}

// sortByLatency returns the healthy brokers of list, lowest latency first, ties by name.
func sortByLatency(list []*broker.Client) []*broker.Client {
	return clientsOf(pickLowestLatency(snapshot(list), len(list)))
}

// GetFreeBrokers returns up to count healthy brokers, lowest latency first.
func (z *Zookeeper) GetFreeBrokers(count int) []*broker.Client {
	return clientsOf(pickLowestLatency(snapshot(z.brokers), count))
}

// healthyBrokers returns every healthy broker, in name order.
func (z *Zookeeper) healthyBrokers() []*broker.Client {
	out := make([]*broker.Client, 0, len(z.brokers))
	for _, b := range z.brokers {
		if b.Healthy() {
			out = append(out, b)
		}
	}
	return out
}
