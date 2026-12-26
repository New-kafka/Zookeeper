package broker

import "time"

// Transition is a health state change produced by one observation.
type Transition int

const (
	// NoChange means the observation did not change the broker's health state.
	NoChange Transition = iota
	// WentDown means the broker crossed the failure threshold and is now unhealthy.
	WentDown
	// CameUp means the broker answered a check and is now healthy.
	CameUp
)

// HealthTracker is the broker health state machine.
//
// A broker starts unhealthy and becomes healthy after one successful check. It becomes unhealthy after
// threshold consecutive failed checks. Going down sets needsRecovery (failover must run), coming back up
// sets needsCleanup (stale copies must be removed). Recovery is retried on later checks while the broker
// stays unhealthy and needsRecovery is still set.
//
// HealthTracker is not safe for concurrent use; Client guards it with its own lock.
type HealthTracker struct {
	threshold     int
	healthy       bool
	failures      int
	latency       time.Duration
	lastError     string
	lastChecked   time.Time
	needsRecovery bool
	needsCleanup  bool
}

// NewHealthTracker returns a tracker that marks a broker unhealthy after threshold consecutive failures.
// A threshold below 1 is treated as 1.
func NewHealthTracker(threshold int) *HealthTracker {
	if threshold < 1 {
		threshold = 1
	}
	return &HealthTracker{threshold: threshold, needsRecovery: true}
}

// Observe records one health check result and returns the resulting state transition.
func (h *HealthTracker) Observe(ok bool, latency time.Duration, errMsg string, now time.Time) Transition {
	h.lastChecked = now
	if ok {
		h.failures = 0
		h.latency = latency
		h.lastError = ""
		if !h.healthy {
			h.healthy = true
			h.needsCleanup = true
			return CameUp
		}
		return NoChange
	}
	h.failures++
	h.lastError = errMsg
	if h.healthy && h.failures >= h.threshold {
		h.healthy = false
		h.needsRecovery = true
		return WentDown
	}
	return NoChange
}

// Healthy reports whether the broker may receive traffic.
func (h *HealthTracker) Healthy() bool { return h.healthy }

// Latency is the duration of the last successful health check.
func (h *HealthTracker) Latency() time.Duration { return h.latency }

// Failures is the number of consecutive failed checks.
func (h *HealthTracker) Failures() int { return h.failures }

// LastError is the message of the most recent failed check, empty after a success.
func (h *HealthTracker) LastError() string { return h.lastError }

// NeedsRecovery reports whether failover must (still) run for this unhealthy broker.
func (h *HealthTracker) NeedsRecovery() bool { return !h.healthy && h.needsRecovery }

// MarkRecovered clears the pending failover after a successful recovery.
func (h *HealthTracker) MarkRecovered() { h.needsRecovery = false }

// NeedsCleanup reports whether a rejoined healthy broker still needs stale-copy cleanup.
func (h *HealthTracker) NeedsCleanup() bool { return h.healthy && h.needsCleanup }

// MarkCleaned clears the pending cleanup after a successful pass.
func (h *HealthTracker) MarkCleaned() { h.needsCleanup = false }
