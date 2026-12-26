package broker

import (
	"testing"
	"time"
)

func TestHealthTrackerStartsUnhealthyAndNeedsRecovery(t *testing.T) {
	h := NewHealthTracker(3)
	if h.Healthy() {
		t.Fatal("a new broker must start unhealthy until its first successful check")
	}
	if !h.NeedsRecovery() {
		t.Fatal("a broker that is down at startup must have failover pending")
	}
}

func TestHealthTrackerTransitions(t *testing.T) {
	now := time.Now()
	h := NewHealthTracker(3)

	if got := h.Observe(true, time.Millisecond, "", now); got != CameUp {
		t.Fatalf("first success: transition = %v, want CameUp", got)
	}
	if h.NeedsRecovery() {
		t.Fatal("recovery pending after a broker came up at startup with nothing to fail over")
	}
	if !h.NeedsCleanup() {
		t.Fatal("a broker that came up must be cleaned of stale copies")
	}
	h.MarkCleaned()
	if h.NeedsCleanup() {
		t.Fatal("cleanup flag not cleared by MarkCleaned")
	}

	for i := 0; i < 2; i++ {
		if got := h.Observe(false, 0, "boom", now); got != NoChange {
			t.Fatalf("failure %d below threshold: transition = %v, want NoChange", i+1, got)
		}
	}
	if !h.Healthy() {
		t.Fatal("broker marked unhealthy before reaching the failure threshold")
	}

	if got := h.Observe(false, 0, "boom", now); got != WentDown {
		t.Fatalf("failure at threshold: transition = %v, want WentDown", got)
	}
	if h.Healthy() {
		t.Fatal("broker still healthy after reaching threshold")
	}
	if !h.NeedsRecovery() {
		t.Fatal("going down must set failover pending")
	}

	if got := h.Observe(false, 0, "boom", now); got != NoChange {
		t.Fatalf("failure while already down: transition = %v, want NoChange", got)
	}
	h.MarkRecovered()
	if h.NeedsRecovery() {
		t.Fatal("failover flag not cleared by MarkRecovered")
	}

	if got := h.Observe(true, 2*time.Millisecond, "", now); got != CameUp {
		t.Fatalf("success after down: transition = %v, want CameUp", got)
	}
	if !h.Healthy() {
		t.Fatal("one success must make the broker healthy again")
	}
	if !h.NeedsCleanup() {
		t.Fatal("rejoin must set cleanup pending")
	}
	if h.Failures() != 0 || h.LastError() != "" {
		t.Fatalf("failure state not reset after success: failures=%d lastErr=%q", h.Failures(), h.LastError())
	}
}

func TestHealthTrackerFailureCounterResetsOnSuccess(t *testing.T) {
	now := time.Now()
	h := NewHealthTracker(2)
	h.Observe(true, 0, "", now)
	h.Observe(false, 0, "x", now)
	h.Observe(true, 0, "", now)
	if got := h.Observe(false, 0, "x", now); got != NoChange {
		t.Fatalf("non-consecutive failures went down: transition = %v", got)
	}
	if !h.Healthy() {
		t.Fatal("broker marked unhealthy by non-consecutive failures")
	}
}

func TestHealthTrackerRecordsLastError(t *testing.T) {
	h := NewHealthTracker(5)
	h.Observe(false, 0, "connection refused", time.Now())
	if h.LastError() != "connection refused" {
		t.Fatalf("LastError = %q", h.LastError())
	}
	if h.Failures() != 1 {
		t.Fatalf("Failures = %d, want 1", h.Failures())
	}
}

func TestHealthTrackerThresholdBelowOneIsOne(t *testing.T) {
	now := time.Now()
	h := NewHealthTracker(0)
	h.Observe(true, 0, "", now)
	if got := h.Observe(false, 0, "x", now); got != WentDown {
		t.Fatalf("threshold 0 should behave as 1: transition = %v", got)
	}
}
