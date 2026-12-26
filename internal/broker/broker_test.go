package broker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, handler http.HandlerFunc, apiKey string) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return NewClient("b1", srv.URL, apiKey, &http.Client{Timeout: 2 * time.Second}, 2)
}

func TestClientSendsAPIKeyAndReportsConflict(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"key already exists"}`))
	}, "k")

	err := c.CreateKey(context.Background(), "q", true)
	if !IsStatus(err, http.StatusConflict) {
		t.Fatalf("want 409 StatusError, got %v", err)
	}
	if !strings.Contains(err.Error(), "key already exists") {
		t.Fatalf("broker error message not surfaced: %v", err)
	}
}

func TestClientWithoutAPIKeySendsNoHeader(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}, "")
	if err := c.Push(context.Background(), "q", []byte("v")); err != nil {
		t.Fatalf("Push without key: %v", err)
	}
}

func TestFrontNoContentMeansEmpty(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}, "")
	_, _, found, err := c.Front(context.Background())
	if err != nil {
		t.Fatalf("Front: %v", err)
	}
	if found {
		t.Fatal("204 must mean nothing to pop")
	}
}

func TestDeleteKeyTreatsNotFoundAsDeleted(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}, "")
	if err := c.DeleteKey(context.Background(), "gone"); err != nil {
		t.Fatalf("404 on delete should be nil, got %v", err)
	}
}

func TestCheckDrivesHealthStateMachine(t *testing.T) {
	var up atomic.Bool
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if up.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}, "")
	ctx := context.Background()

	if tr, err := c.Check(ctx); tr != NoChange || err == nil {
		t.Fatalf("first failed check on a new broker: tr=%v err=%v", tr, err)
	}
	up.Store(true)
	if tr, err := c.Check(ctx); tr != CameUp || err != nil {
		t.Fatalf("first successful check: tr=%v err=%v, want CameUp", tr, err)
	}
	if !c.Healthy() {
		t.Fatal("client not healthy after successful check")
	}

	up.Store(false)
	if tr, _ := c.Check(ctx); tr != NoChange {
		t.Fatalf("first failure after healthy: tr=%v, want NoChange (threshold 2)", tr)
	}
	if tr, _ := c.Check(ctx); tr != WentDown {
		t.Fatalf("second failure: tr=%v, want WentDown", tr)
	}
	if c.Healthy() || !c.NeedsRecovery() {
		t.Fatal("after WentDown the broker must be unhealthy with recovery pending")
	}

	snap := c.Snapshot()
	if snap.Healthy || snap.ConsecutiveFailures != 2 || snap.LastError == "" {
		t.Fatalf("snapshot = %+v", snap)
	}
}
