package zookeeper

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"Zookeeper/internal/config"
)

// newTestZK builds a coordinator whose brokers are the given fakes. Background loops are effectively off.
func newTestZK(db *sql.DB, replica int, apiKey string, fbs ...*fakeBroker) *Zookeeper {
	cfg := &config.Config{
		Port:                      8000,
		HealthCheckPath:           "/healthz",
		Replica:                   replica,
		BrokerHealthCheckInterval: time.Hour,
		BrokerRequestTimeout:      2 * time.Second,
		BrokerFailureThreshold:    1,
		AutoScalingInterval:       time.Hour,
		ScaleFactor:               2,
		APIKey:                    apiKey,
	}
	for i, fb := range fbs {
		cfg.Brokers = append(cfg.Brokers, config.BrokerConfig{
			Name: fmt.Sprintf("b%d", i+1),
			Host: fb.srv.URL,
		})
	}
	return New(cfg, db)
}

// startZK starts a coordinator (one synchronous health check per broker) and stops it at test end.
func startZK(t *testing.T, db *sql.DB, replica int, apiKey string, fbs ...*fakeBroker) http.Handler {
	t.Helper()
	z := newTestZK(db, replica, apiKey, fbs...)
	if err := z.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(z.Stop)
	return z.Router()
}

func doRequest(h http.Handler, method, path, body, apiKey string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPushReturns503WhenNoBrokerIsHealthy(t *testing.T) {
	b1 := newFakeBroker(t)
	b2 := newFakeBroker(t)
	b1.setDown(true)
	b2.setDown(true)
	// db is nil: the quorum check must answer before any database access.
	h := startZK(t, nil, 1, "", b1, b2)

	rec := doRequest(h, http.MethodPost, "/push", `{"key":"k","value":"aGk="}`, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", rec.Code, rec.Body.String())
	}
}

func TestPushReturns503WhenFewerHealthyThanReplica(t *testing.T) {
	up := newFakeBroker(t)
	down := newFakeBroker(t)
	down.setDown(true)
	h := startZK(t, nil, 2, "", up, down)

	rec := doRequest(h, http.MethodPost, "/push", `{"key":"k","value":"aGk="}`, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (1 healthy, replica 2); body %s", rec.Code, rec.Body.String())
	}
	rec = doRequest(h, http.MethodPost, "/push_batch", `{"key":"k","values":["aGk="]}`, "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("push_batch status = %d, want 503", rec.Code)
	}
}

func TestPushRejectsBadRequests(t *testing.T) {
	up := newFakeBroker(t)
	h := startZK(t, nil, 1, "", up)

	if rec := doRequest(h, http.MethodPost, "/push", `{"value":"aGk="}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key: status = %d, want 400", rec.Code)
	}
	if rec := doRequest(h, http.MethodPost, "/push", `not json`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: status = %d, want 400", rec.Code)
	}
	if rec := doRequest(h, http.MethodPost, "/push_batch", `{"key":"k","values":[]}`, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty batch: status = %d, want 400", rec.Code)
	}
}

func TestAPIKeyProtectsAdminAndDataRoutes(t *testing.T) {
	up := newFakeBroker(t)
	h := startZK(t, nil, 1, "s3cret", up)

	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/push"},
		{http.MethodPost, "/push_batch"},
		{http.MethodPost, "/pop"},
		{http.MethodGet, "/queues"},
		{http.MethodGet, "/brokers"},
	} {
		if rec := doRequest(h, route.method, route.path, "", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without key: status = %d, want 401", route.method, route.path, rec.Code)
		}
		if rec := doRequest(h, route.method, route.path, "", "wrong"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with wrong key: status = %d, want 401", route.method, route.path, rec.Code)
		}
	}

	rec := doRequest(h, http.MethodGet, "/brokers", "", "s3cret")
	if rec.Code != http.StatusOK {
		t.Fatalf("/brokers with key: status = %d, body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"name":"b1"`) {
		t.Fatalf("/brokers body does not list b1: %s", rec.Body.String())
	}

	// /healthz is open: it may answer 503 (no database in this test) but never 401.
	if rec := doRequest(h, http.MethodGet, "/healthz", "", ""); rec.Code == http.StatusUnauthorized {
		t.Fatal("/healthz must not require the API key")
	}
}

func TestBrokersEndpointReportsHealth(t *testing.T) {
	up := newFakeBroker(t)
	down := newFakeBroker(t)
	down.setDown(true)
	h := startZK(t, nil, 1, "", up, down)

	rec := doRequest(h, http.MethodGet, "/brokers", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"name":"b1","host"`) || !strings.Contains(body, `"healthy":true`) {
		t.Fatalf("b1 should be healthy: %s", body)
	}
	if !strings.Contains(body, `"healthy":false`) {
		t.Fatalf("b2 should be unhealthy: %s", body)
	}
}
