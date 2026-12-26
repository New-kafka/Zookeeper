package zookeeper

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"Zookeeper/internal/config"

	_ "github.com/lib/pq"
)

// OpenDB opens the coordinator database and verifies the connection.
func OpenDB(pg config.PostgresConfig) (*sql.DB, error) {
	sslmode := pg.SSLMode
	if sslmode == "" {
		sslmode = "disable"
	}
	dsn := fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		quoteConnValue(pg.Host), pg.Port, quoteConnValue(pg.User),
		quoteConnValue(pg.Password), quoteConnValue(pg.DBName), quoteConnValue(sslmode))

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres at %s:%d: %w", pg.Host, pg.Port, err)
	}
	return db, nil
}

// quoteConnValue quotes a libpq key=value connection string value.
func quoteConnValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return "'" + s + "'"
}

// ensureSchema creates the tables and the one-master-per-key index. It is idempotent.
func ensureSchema(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS queues (
			queue VARCHAR(255) NOT NULL,
			is_master BOOLEAN DEFAULT false,
			broker VARCHAR(255) NOT NULL,
			PRIMARY KEY (queue, broker)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS queues_one_master ON queues(queue) WHERE is_master`,
		`CREATE TABLE IF NOT EXISTS replica_repairs (
			queue VARCHAR(255) NOT NULL,
			broker VARCHAR(255) NOT NULL,
			PRIMARY KEY (queue, broker)
		)`,
		// stale_copies lists copies that must be deleted from a broker because the placement table no
		// longer assigns them there. The repair loop drains it.
		`CREATE TABLE IF NOT EXISTS stale_copies (
			queue VARCHAR(255) NOT NULL,
			broker VARCHAR(255) NOT NULL,
			PRIMARY KEY (queue, broker)
		)`,
	}
	for i, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("schema statement %d: %w", i+1, err)
		}
	}
	return nil
}
