package zookeeper

import (
	"reflect"
	"testing"
	"time"
)

func candidateNames(cands []candidate) []string {
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.name)
	}
	return out
}

func testCandidates() []candidate {
	return []candidate{
		{name: "b", healthy: true, latency: 5 * time.Millisecond},
		{name: "a", healthy: true, latency: 5 * time.Millisecond},
		{name: "c", healthy: true, latency: 1 * time.Millisecond},
		{name: "d", healthy: false, latency: 0},
		{name: "e", healthy: true, latency: 10 * time.Millisecond},
	}
}

func TestPickLowestLatencyOrdersByLatencyThenName(t *testing.T) {
	got := candidateNames(pickLowestLatency(testCandidates(), 3))
	want := []string{"c", "a", "b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pickLowestLatency(3) = %v, want %v", got, want)
	}
}

func TestPickLowestLatencyExcludesUnhealthy(t *testing.T) {
	got := candidateNames(pickLowestLatency(testCandidates(), 10))
	want := []string{"c", "a", "b", "e"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pickLowestLatency(10) = %v, want %v (d is unhealthy)", got, want)
	}
}

func TestPickLowestLatencyIsDeterministicAcrossInputOrder(t *testing.T) {
	forward := testCandidates()
	reversed := make([]candidate, 0, len(forward))
	for i := len(forward) - 1; i >= 0; i-- {
		reversed = append(reversed, forward[i])
	}
	a := candidateNames(pickLowestLatency(forward, 2))
	b := candidateNames(pickLowestLatency(reversed, 2))
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("order depends on input order: %v vs %v", a, b)
	}
}

func TestPickLowestLatencyEdgeCounts(t *testing.T) {
	if got := pickLowestLatency(testCandidates(), 0); len(got) != 0 {
		t.Fatalf("n=0 returned %v", candidateNames(got))
	}
	if got := pickLowestLatency(testCandidates(), -4); len(got) != 0 {
		t.Fatalf("n<0 returned %v", candidateNames(got))
	}
	if got := candidateNames(pickLowestLatency(testCandidates(), 1)); !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("n=1 returned %v, want [c]", got)
	}
	if got := pickLowestLatency(nil, 2); len(got) != 0 {
		t.Fatalf("nil input returned %v", candidateNames(got))
	}
}
