package zookeeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"Zookeeper/internal/types"
)

// TestPushPopEndToEnd needs a PostgreSQL database. It runs only when TEST_DATABASE_URL is set; point it at a
// disposable database, because the test writes placement rows for its own randomly named key and removes them
// at the end. It does not drop or truncate anything.
func TestPushPopEndToEnd(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping database-backed test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if err := ensureSchema(ctx, db); err != nil {
		t.Fatalf("schema: %v", err)
	}

	key := fmt.Sprintf("zk-test-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM queues WHERE queue = $1", key)
		_, _ = db.Exec("DELETE FROM replica_repairs WHERE queue = $1", key)
	})

	b1 := newFakeBroker(t)
	b2 := newFakeBroker(t)
	h := startZK(t, db, 2, "", b1, b2)

	values := []string{"one", "two", "three"}
	for _, v := range values {
		body, err := json.Marshal(types.Element{Key: key, Value: []byte(v)})
		if err != nil {
			t.Fatal(err)
		}
		if rec := doRequest(h, http.MethodPost, "/push", string(body), ""); rec.Code != http.StatusOK {
			t.Fatalf("push %q: status %d body %s", v, rec.Code, rec.Body.String())
		}
	}

	// Master and replica each hold all three values after the writes.
	if b1.depth(key)+b2.depth(key) != 2*len(values) {
		t.Fatalf("expected %d copies in total, got b1=%d b2=%d", 2*len(values), b1.depth(key), b2.depth(key))
	}

	var masters, total int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FILTER (WHERE is_master), COUNT(*) FROM queues WHERE queue = $1", key,
	).Scan(&masters, &total); err != nil {
		t.Fatalf("placement query: %v", err)
	}
	if masters != 1 || total != 2 {
		t.Fatalf("placement: masters=%d total=%d, want 1 and 2", masters, total)
	}

	for _, want := range values {
		rec := doRequest(h, http.MethodPost, "/pop", "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("pop: status %d body %s", rec.Code, rec.Body.String())
		}
		var got struct {
			Message string `json:"message"`
			Key     string `json:"key"`
			Value   []byte `json:"value"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode pop: %v", err)
		}
		if got.Message != "ok" || got.Key != key || string(got.Value) != want {
			t.Fatalf("pop = %+v, want value %q for key %q", got, want, key)
		}
	}

	if rec := doRequest(h, http.MethodPost, "/pop", "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("pop on empty key: status %d, want 204", rec.Code)
	}
	if b1.depth(key) != 0 || b2.depth(key) != 0 {
		t.Fatalf("replicas not acked: b1=%d b2=%d", b1.depth(key), b2.depth(key))
	}
}
