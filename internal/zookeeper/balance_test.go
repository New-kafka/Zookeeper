package zookeeper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"Zookeeper/internal/broker"
)

// noBackoff makes delete retries immediate for the duration of one test.
func noBackoff(t *testing.T) {
	t.Helper()
	saved := deleteBackoff
	deleteBackoff = 0
	t.Cleanup(func() { deleteBackoff = saved })
}

// clientOf returns the coordinator's client for the named broker.
func clientOf(t *testing.T, z *Zookeeper, name string) *broker.Client {
	t.Helper()
	b := z.byName[name]
	if b == nil {
		t.Fatalf("no broker named %s", name)
	}
	return b
}

func TestDeleteWithRetryRecoversFromTransientFailures(t *testing.T) {
	noBackoff(t)
	fb := newFakeBroker(t)
	z := newTestZK(nil, 1, "", fb)
	fb.put("k", true, []byte("v"))

	fb.failNextDeletes(deleteAttempts - 1)
	if err := z.deleteWithRetry("k", clientOf(t, z, "b1")); err != nil {
		t.Fatalf("deleteWithRetry after %d transient failures: %v", deleteAttempts-1, err)
	}
	if fb.depth("k") != -1 {
		t.Fatalf("key still on broker after successful retry")
	}
}

func TestDeleteWithRetryMakesExactlyDeleteAttempts(t *testing.T) {
	noBackoff(t)
	fb := newFakeBroker(t)
	z := newTestZK(nil, 1, "", fb)
	fb.put("k", true, []byte("v"))

	// One more failure than attempts is injected. If deleteWithRetry stops after deleteAttempts tries, the
	// first call fails and one injected failure is left for the second call, which then succeeds on its
	// second try.
	fb.failNextDeletes(deleteAttempts + 1)
	if err := z.deleteWithRetry("k", clientOf(t, z, "b1")); err == nil {
		t.Fatal("deleteWithRetry succeeded although every attempt failed")
	}
	if fb.depth("k") == -1 {
		t.Fatal("key vanished although every delete failed")
	}
	if err := z.deleteWithRetry("k", clientOf(t, z, "b1")); err != nil {
		t.Fatalf("second call: %v", err)
	}
}

func TestDemoteCopyMustSucceed(t *testing.T) {
	fb := newFakeBroker(t)
	z := newTestZK(nil, 1, "", fb)
	b := clientOf(t, z, "b1")
	fb.put("k", true, []byte("v"))

	fb.setFailSetMaster(true)
	if err := z.demoteCopy("k", b); err == nil {
		t.Fatal("demoteCopy reported success although set_master failed")
	}
	if !fb.isMaster("k") {
		t.Fatal("copy lost its master flag although set_master failed")
	}

	fb.setFailSetMaster(false)
	if err := z.demoteCopy("k", b); err != nil {
		t.Fatalf("demoteCopy: %v", err)
	}
	if fb.isMaster("k") {
		t.Fatal("copy still master after demoteCopy")
	}
}

func TestRemoveCopyDeletesWhenRetryWorks(t *testing.T) {
	noBackoff(t)
	fb := newFakeBroker(t)
	z := newTestZK(nil, 1, "", fb)
	fb.put("k", true, []byte("v"))

	fb.failNextDeletes(1)
	if err := z.removeCopy("k", clientOf(t, z, "b1")); err != nil {
		t.Fatalf("removeCopy: %v", err)
	}
	if fb.depth("k") != -1 {
		t.Fatal("copy not removed")
	}
}

func TestPlanRejoinCleanup(t *testing.T) {
	keys := func(names ...string) []string { return names }
	set := func(names ...string) map[string]bool {
		m := make(map[string]bool, len(names))
		for _, n := range names {
			m[n] = true
		}
		return m
	}

	t.Run("empty placement refuses and deletes nothing", func(t *testing.T) {
		stale, err := planRejoinCleanup(keys("a", "b"), set())
		if err == nil {
			t.Fatal("expected refusal when placement records no keys for the broker")
		}
		if len(stale) != 0 {
			t.Fatalf("stale = %v, want none", stale)
		}
	})

	t.Run("nothing on broker is a no-op even with empty placement", func(t *testing.T) {
		stale, err := planRejoinCleanup(nil, set())
		if err != nil || len(stale) != 0 {
			t.Fatalf("stale=%v err=%v, want nothing", stale, err)
		}
	})

	t.Run("holding more than 2*recorded+slack refuses", func(t *testing.T) {
		recorded := set("a")
		many := make([]string, 0, 2*len(recorded)+rejoinSlack+1)
		for i := 0; i < 2*len(recorded)+rejoinSlack+1; i++ {
			many = append(many, fmt.Sprintf("k%d", i))
		}
		stale, err := planRejoinCleanup(many, recorded)
		if err == nil {
			t.Fatal("expected refusal above the safe multiple")
		}
		if len(stale) != 0 {
			t.Fatalf("stale = %v, want none", stale)
		}
	})

	t.Run("at the limit is allowed", func(t *testing.T) {
		recorded := set("a")
		atLimit := make([]string, 0, 2*len(recorded)+rejoinSlack)
		for i := 0; i < 2*len(recorded)+rejoinSlack; i++ {
			atLimit = append(atLimit, fmt.Sprintf("k%d", i))
		}
		if _, err := planRejoinCleanup(atLimit, recorded); err != nil {
			t.Fatalf("at the limit: %v", err)
		}
	})

	t.Run("normal case deletes only unlisted keys", func(t *testing.T) {
		stale, err := planRejoinCleanup(keys("a", "b", "c"), set("a", "b"))
		if err != nil {
			t.Fatalf("unexpected refusal: %v", err)
		}
		if len(stale) != 1 || stale[0] != "c" {
			t.Fatalf("stale = %v, want [c]", stale)
		}
	})
}

func TestCleanupRejoinedDoesNothingWhenDisabled(t *testing.T) {
	fb := newFakeBroker(t)
	z := newTestZK(nil, 1, "", fb) // allow_rejoin_cleanup defaults to false; db is nil, so any DB access would panic
	fb.put("a", true, []byte("v"))
	fb.put("b", false)

	if err := z.CleanupRejoined(context.Background(), clientOf(t, z, "b1")); err != nil {
		t.Fatalf("CleanupRejoined with flag off: %v", err)
	}
	if fb.depth("a") == -1 || fb.depth("b") == -1 {
		t.Fatal("cleanup deleted copies although allow_rejoin_cleanup is off")
	}
}

// healthyZK builds a coordinator over the fakes and marks every reachable one healthy, without starting loops.
func healthyZK(t *testing.T, replica int, fbs ...*fakeBroker) *Zookeeper {
	t.Helper()
	z := newTestZK(nil, replica, "", fbs...)
	z.checkAllBrokers(context.Background())
	return z
}

func TestChoosePromotionSkipsStaleReplica(t *testing.T) {
	stale := newFakeBroker(t)
	fresh := newFakeBroker(t)
	z := healthyZK(t, 2, stale, fresh)
	staleB, freshB := clientOf(t, z, "b1"), clientOf(t, z, "b2")

	// The stale replica has more depth, so without the stale filter it would win.
	depths := map[string]map[string]int64{
		"b1": {"k": 9},
		"b2": {"k": 3},
	}
	p := &keyPlacement{
		replicas: []*broker.Client{staleB, freshB},
		stale:    map[string]bool{"b1": true},
	}
	got, err := choosePromotion("k", p, depths)
	if err != nil {
		t.Fatalf("choosePromotion: %v", err)
	}
	if got.Name != "b2" {
		t.Fatalf("chose %s, want the fresh replica b2", got.Name)
	}
}

func TestChoosePromotionFailsWithOnlyStaleReplicas(t *testing.T) {
	a := newFakeBroker(t)
	b := newFakeBroker(t)
	z := healthyZK(t, 2, a, b)

	p := &keyPlacement{
		replicas: []*broker.Client{clientOf(t, z, "b1"), clientOf(t, z, "b2")},
		stale:    map[string]bool{"b1": true, "b2": true},
	}
	got, err := choosePromotion("k", p, nil)
	if err == nil {
		t.Fatalf("promoted %v although every replica is stale", got)
	}
	if got != nil {
		t.Fatalf("returned %s with an error", got.Name)
	}
}

func TestChoosePromotionFailsWithNoReplica(t *testing.T) {
	if _, err := choosePromotion("k", &keyPlacement{}, nil); err == nil {
		t.Fatal("expected an error when the key has no replica")
	}
}

func TestRecoverKeysContinuesAfterFailure(t *testing.T) {
	var seen []string
	promoted, err := recoverKeys([]string{"k1", "k2"}, func(key string) (bool, error) {
		seen = append(seen, key)
		if key == "k1" {
			return false, errors.New("no healthy up-to-date replica")
		}
		return true, nil
	})
	if len(seen) != 2 || seen[1] != "k2" {
		t.Fatalf("keys processed = %v, want both k1 and k2", seen)
	}
	if promoted != 1 {
		t.Fatalf("promoted = %d, want 1", promoted)
	}
	if err == nil {
		t.Fatal("expected the k1 failure to be returned")
	}
	if !strings.Contains(err.Error(), "k1") {
		t.Fatalf("error %q does not mention k1", err)
	}
	if strings.Contains(err.Error(), "k2") {
		t.Fatalf("error %q mentions k2, which succeeded", err)
	}
}

func TestRecoverKeysNilWhenAllSucceed(t *testing.T) {
	promoted, err := recoverKeys([]string{"k1", "k2"}, func(string) (bool, error) { return true, nil })
	if err != nil || promoted != 2 {
		t.Fatalf("promoted=%d err=%v, want 2 and nil", promoted, err)
	}
}

// TestRecoverFromFailureSkipsKeyWithoutReplica needs a PostgreSQL database. It runs only when TEST_DATABASE_URL
// is set, and it removes the placement rows it creates for its randomly named keys.
func TestRecoverFromFailureSkipsKeyWithoutReplica(t *testing.T) {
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
	if err := ensureSchema(ctx, db); err != nil {
		t.Fatalf("schema: %v", err)
	}

	stamp := time.Now().UnixNano()
	lonely := fmt.Sprintf("zk-test-lonely-%d", stamp)
	paired := fmt.Sprintf("zk-test-paired-%d", stamp)
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM queues WHERE queue IN ($1, $2)", lonely, paired)
		_, _ = db.Exec("DELETE FROM replica_repairs WHERE queue IN ($1, $2)", lonely, paired)
	})

	dead := newFakeBroker(t)  // b1, down
	alive := newFakeBroker(t) // b2
	dead.setDown(true)
	z := healthyZK(t, 1, dead, alive)
	deadB := clientOf(t, z, "b1")
	z.db = db

	// lonely: master on the dead broker, no replica at all. paired: master on dead, one replica on b2.
	alive.put(paired, false, []byte("x"))
	for _, row := range []struct {
		key    string
		broker string
		master bool
	}{{lonely, "b1", true}, {paired, "b1", true}, {paired, "b2", false}} {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO queues (queue, broker, is_master) VALUES ($1, $2, $3)", row.key, row.broker, row.master,
		); err != nil {
			t.Fatalf("seed placement: %v", err)
		}
	}

	err = z.RecoverFromFailure(ctx, deadB)
	if err == nil || !strings.Contains(err.Error(), lonely) {
		t.Fatalf("RecoverFromFailure error = %v, want one naming %s", err, lonely)
	}
	if !alive.isMaster(paired) {
		t.Fatal("paired key was not promoted on b2 although lonely failed first")
	}

	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM queues WHERE queue = $1 AND broker = 'b1' AND is_master", lonely).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 1 {
		t.Fatalf("lonely key lost its dead master row; it must stay for retry (count %d)", n)
	}
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM queues WHERE queue = $1 AND broker = 'b1'", paired).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 0 {
		t.Fatalf("paired key still references the dead broker (count %d)", n)
	}
}
