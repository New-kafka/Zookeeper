package zookeeper

import (
	"context"
	"database/sql"
	"io"
	"sync"
	"sync/atomic"

	log "github.com/sirupsen/logrus"
)

// leaderLockID is the fixed PostgreSQL advisory lock id that elects the leader.
const leaderLockID int64 = 727272001

// leaderElector holds a session-level PostgreSQL advisory lock on a dedicated connection. Only the
// leader runs rebalancing, failover and repair. The lock is released when the session ends, so a crashed
// leader frees it automatically.
type leaderElector struct {
	db     *sql.DB
	mu     sync.Mutex
	conn   *sql.Conn
	leader atomic.Bool
}

func newLeaderElector(db *sql.DB) *leaderElector {
	return &leaderElector{db: db}
}

// IsLeader reports whether this instance currently holds the lock.
func (l *leaderElector) IsLeader() bool {
	return l.leader.Load()
}

// Tick tries to acquire the lock (or confirms it is still held). It is called on every election interval.
func (l *leaderElector) Tick(ctx context.Context) bool {
	if l.db == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.conn == nil {
		conn, err := l.db.Conn(ctx)
		if err != nil {
			log.WithError(err).Warn("leader election: could not get a database connection")
			l.setLeader(false)
			return false
		}
		l.conn = conn
	}

	var got bool
	if err := l.conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", leaderLockID).Scan(&got); err != nil {
		log.WithError(err).Warn("leader election: lock query failed")
		l.dropConn()
		return false
	}
	l.setLeader(got)
	return got
}

// Release gives up the lock by ending the session that holds it.
func (l *leaderElector) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dropConn()
}

func (l *leaderElector) setLeader(v bool) {
	if l.leader.Swap(v) != v {
		if v {
			log.Info("this instance is now the leader")
		} else {
			log.Info("this instance is no longer the leader")
		}
	}
}

// dropConn ends the session holding the lock. Closing the driver connection is what releases a
// session-level advisory lock; returning the sql.Conn to the pool alone would keep it.
func (l *leaderElector) dropConn() {
	l.setLeader(false)
	if l.conn == nil {
		return
	}
	_ = l.conn.Raw(func(driverConn interface{}) error {
		if c, ok := driverConn.(io.Closer); ok {
			return c.Close()
		}
		return nil
	})
	_ = l.conn.Close()
	l.conn = nil
}
