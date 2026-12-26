// Package zookeeper implements the coordinator. It routes writes and pops to Brokers, keeps the queues
// placement table in PostgreSQL, and runs health checks, failover, rebalancing and replica repair.
package zookeeper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"Zookeeper/internal/broker"
	"Zookeeper/internal/config"
	"Zookeeper/internal/metrics"

	log "github.com/sirupsen/logrus"
)

// Zookeeper is the coordinator. Build it with New, then call Run (or Start and Stop when embedding).
type Zookeeper struct {
	cfg       *config.Config
	db        *sql.DB
	replica   int
	brokers   []*broker.Client // sorted by name
	byName    map[string]*broker.Client
	locks     keyLocks
	leader    *leaderElector
	popCursor atomic.Uint64
	wg        sync.WaitGroup
	cancel    context.CancelFunc
}

// New builds a coordinator for cfg. db may be nil only in tests that never reach the placement table.
// New starts nothing; call Start or Run for that.
func New(cfg *config.Config, db *sql.DB) *Zookeeper {
	httpc := &http.Client{Timeout: cfg.BrokerRequestTimeout}
	z := &Zookeeper{
		cfg:     cfg,
		db:      db,
		replica: cfg.Replica,
		byName:  make(map[string]*broker.Client, len(cfg.Brokers)),
		leader:  newLeaderElector(db),
	}
	for _, bc := range cfg.Brokers {
		b := broker.NewClient(bc.Name, bc.Host, cfg.BrokerAPIKey, httpc, cfg.BrokerFailureThreshold)
		z.brokers = append(z.brokers, b)
		z.byName[bc.Name] = b
	}
	sort.Slice(z.brokers, func(i, j int) bool { return z.brokers[i].Name < z.brokers[j].Name })
	return z
}

// Start prepares the schema, runs one synchronous health check per broker, and then starts the
// background loops. It returns once the coordinator is ready to serve. Stop must be called afterwards.
func (z *Zookeeper) Start(ctx context.Context) error {
	if z.db != nil {
		if err := ensureSchema(ctx, z.db); err != nil {
			return fmt.Errorf("prepare schema: %w", err)
		}
	}
	loopCtx, cancel := context.WithCancel(ctx)
	z.cancel = cancel

	z.checkAllBrokers(loopCtx)
	for _, b := range z.brokers {
		b := b
		z.goLoop(loopCtx, func(ctx context.Context) { z.runHealthChecker(ctx, b) })
	}
	z.goLoop(loopCtx, z.runElection)
	z.goLoop(loopCtx, z.runLoadBalancer)
	z.goLoop(loopCtx, z.runRepair)
	return nil
}

// Stop cancels the background loops, waits for them to exit and releases the leader lock.
// It does not close the database.
func (z *Zookeeper) Stop() {
	if z.cancel != nil {
		z.cancel()
	}
	z.wg.Wait()
	z.leader.Release()
}

// Run starts the coordinator and serves HTTP until ctx is cancelled, then shuts down gracefully.
func (z *Zookeeper) Run(ctx context.Context) error {
	if err := z.Start(ctx); err != nil {
		return err
	}
	defer z.Stop()

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", z.cfg.Port),
		Handler:           z.Router(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.WithField("port", z.cfg.Port).Info("zookeeper listening")

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down: draining in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("http shutdown: %w", err)
	}
	return nil
}

// goLoop runs fn in a goroutine tracked by z.wg.
func (z *Zookeeper) goLoop(ctx context.Context, fn func(context.Context)) {
	z.wg.Add(1)
	go func() {
		defer z.wg.Done()
		fn(ctx)
	}()
}

// checkAllBrokers runs one health check per broker in parallel and waits for all of them.
func (z *Zookeeper) checkAllBrokers(ctx context.Context) {
	var wg sync.WaitGroup
	for _, b := range z.brokers {
		wg.Add(1)
		go func(b *broker.Client) {
			defer wg.Done()
			z.checkBroker(ctx, b)
		}(b)
	}
	wg.Wait()
}

// runHealthChecker checks one broker every broker_health_check_interval until ctx ends.
func (z *Zookeeper) runHealthChecker(ctx context.Context, b *broker.Client) {
	ticker := time.NewTicker(z.cfg.BrokerHealthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			z.checkBroker(ctx, b)
		}
	}
}

// checkBroker runs one health check, reports state transitions, and (on the leader only) runs failover
// and rejoin cleanup for the broker when they are pending.
func (z *Zookeeper) checkBroker(ctx context.Context, b *broker.Client) {
	cctx, cancel := context.WithTimeout(ctx, z.cfg.BrokerRequestTimeout)
	tr, err := b.Check(cctx)
	cancel()

	switch tr {
	case broker.CameUp:
		metrics.BrokerHealthy.WithLabelValues(b.Name).Set(1)
		log.WithField("broker", b.Name).Info("broker is healthy")
	case broker.WentDown:
		metrics.BrokerHealthy.WithLabelValues(b.Name).Set(0)
		log.WithField("broker", b.Name).WithError(err).Warn("broker is unhealthy")
	default:
		if err != nil {
			log.WithField("broker", b.Name).WithError(err).Debug("health check failed")
		}
	}

	if !z.leader.IsLeader() {
		return
	}
	if b.NeedsRecovery() {
		if err := z.RecoverFromFailure(ctx, b); err != nil {
			log.WithField("broker", b.Name).WithError(err).Warn("failover incomplete; retrying on next check")
		} else {
			b.MarkRecovered()
		}
	}
	if b.NeedsCleanup() {
		if err := z.CleanupRejoined(ctx, b); err != nil {
			log.WithField("broker", b.Name).WithError(err).Warn("rejoin cleanup incomplete; retrying on next check")
		} else {
			b.MarkCleaned()
		}
	}
}

// runElection tries to take the leader lock every broker_health_check_interval.
func (z *Zookeeper) runElection(ctx context.Context) {
	z.leader.Tick(ctx)
	ticker := time.NewTicker(z.cfg.BrokerHealthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			z.leader.Tick(ctx)
		}
	}
}

// runLoadBalancer runs the leader's rebalancing every auto_scaling_interval.
func (z *Zookeeper) runLoadBalancer(ctx context.Context) {
	ticker := time.NewTicker(z.cfg.AutoScalingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if z.leader.IsLeader() {
				z.rebalanceOnce(ctx)
			}
		}
	}
}

// runRepair runs the leader's replica repair and replication-factor restore every health-check interval.
func (z *Zookeeper) runRepair(ctx context.Context) {
	ticker := time.NewTicker(z.cfg.BrokerHealthCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if z.leader.IsLeader() {
				z.repairOnce(ctx)
			}
		}
	}
}
