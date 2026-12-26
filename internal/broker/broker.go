// Package broker is the HTTP client Zookeeper uses to talk to one Broker.
package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// maxResponseBytes bounds how much of a broker response is read.
const maxResponseBytes = 64 << 20

// StatusError is returned for any non-2xx broker response.
type StatusError struct {
	Method  string
	Path    string
	Code    int
	Message string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("broker %s %s: status %d: %s", e.Method, e.Path, e.Code, e.Message)
}

// IsStatus reports whether err is a broker response with the given HTTP status code.
func IsStatus(err error, code int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == code
}

// KeyInfo is one entry of GET /keys.
type KeyInfo struct {
	Key      string `json:"key"`
	IsMaster bool   `json:"isMaster"`
	Depth    int64  `json:"depth"`
}

// Status is a point-in-time view of one broker, served by GET /brokers.
type Status struct {
	Name                string  `json:"name"`
	Host                string  `json:"host"`
	Healthy             bool    `json:"healthy"`
	LatencyMs           float64 `json:"latency_ms"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	LastError           string  `json:"last_error,omitempty"`
}

// Client talks to one broker. It is safe for concurrent use: the Broker serialises its own work, so the
// client holds no request lock. Only the health state is locked.
type Client struct {
	Name string
	Host string

	apiKey string
	httpc  *http.Client

	mu     sync.RWMutex
	health *HealthTracker
}

// NewClient returns a client for the broker at host. httpClient is shared between brokers and carries the
// request timeout. apiKey, when non-empty, is sent as X-API-Key on every request.
func NewClient(name, host, apiKey string, httpClient *http.Client, failureThreshold int) *Client {
	return &Client{
		Name:   name,
		Host:   strings.TrimRight(host, "/"),
		apiKey: apiKey,
		httpc:  httpClient,
		health: NewHealthTracker(failureThreshold),
	}
}

// Healthy reports whether the broker may receive traffic.
func (c *Client) Healthy() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.health.Healthy()
}

// Latency is the duration of the last successful health check.
func (c *Client) Latency() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.health.Latency()
}

// Snapshot returns the current health view of the broker.
func (c *Client) Snapshot() Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Status{
		Name:                c.Name,
		Host:                c.Host,
		Healthy:             c.health.Healthy(),
		LatencyMs:           float64(c.health.Latency()) / float64(time.Millisecond),
		ConsecutiveFailures: c.health.Failures(),
		LastError:           c.health.LastError(),
	}
}

// Check runs GET /healthz, updates the health state and reports the resulting transition.
func (c *Client) Check(ctx context.Context) (Transition, error) {
	start := time.Now()
	_, err := c.do(ctx, http.MethodGet, "/healthz", nil, nil)
	latency := time.Since(start)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	c.mu.Lock()
	tr := c.health.Observe(err == nil, latency, msg, time.Now())
	c.mu.Unlock()
	return tr, err
}

// NeedsRecovery reports whether failover is pending for this broker.
func (c *Client) NeedsRecovery() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.health.NeedsRecovery()
}

// MarkRecovered clears the pending failover.
func (c *Client) MarkRecovered() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health.MarkRecovered()
}

// NeedsCleanup reports whether stale copies on this rejoined broker must be removed.
func (c *Client) NeedsCleanup() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.health.NeedsCleanup()
}

// MarkCleaned clears the pending stale-copy cleanup.
func (c *Client) MarkCleaned() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.health.MarkCleaned()
}

type createKeyRequest struct {
	Key      string `json:"key"`
	IsMaster bool   `json:"isMaster"`
}

type setMasterRequest struct {
	MasterStatus bool `json:"masterStatus"`
}

type valueRequest struct {
	Value []byte `json:"value"`
}

type valuesRequest struct {
	Values [][]byte `json:"values"`
}

type importRequest struct {
	Key      string   `json:"key"`
	IsMaster bool     `json:"isMaster"`
	Values   [][]byte `json:"values"`
}

// CreateKey creates key on the broker (POST /key). A 409 StatusError means it already exists.
func (c *Client) CreateKey(ctx context.Context, key string, isMaster bool) error {
	_, err := c.do(ctx, http.MethodPost, "/key", createKeyRequest{Key: key, IsMaster: isMaster}, nil)
	return err
}

// DeleteKey removes key from the broker (DELETE /key/:key). A missing key is not an error.
func (c *Client) DeleteKey(ctx context.Context, key string) error {
	_, err := c.do(ctx, http.MethodDelete, keyPath(key, ""), nil, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// ListKeys returns every key the broker holds (GET /keys).
func (c *Client) ListKeys(ctx context.Context) ([]KeyInfo, error) {
	var out struct {
		Keys []KeyInfo `json:"keys"`
	}
	if _, err := c.do(ctx, http.MethodGet, "/keys", nil, &out); err != nil {
		return nil, err
	}
	return out.Keys, nil
}

// SetMaster changes the master flag of key on the broker (POST /key/:key/set_master).
func (c *Client) SetMaster(ctx context.Context, key string, master bool) error {
	_, err := c.do(ctx, http.MethodPost, keyPath(key, "/set_master"), setMasterRequest{MasterStatus: master}, nil)
	return err
}

// Push appends one value to key (POST /key/:key/push).
func (c *Client) Push(ctx context.Context, key string, value []byte) error {
	if value == nil {
		value = []byte{}
	}
	_, err := c.do(ctx, http.MethodPost, keyPath(key, "/push"), valueRequest{Value: value}, nil)
	return err
}

// PushBatch appends values to key atomically (POST /key/:key/push_batch).
func (c *Client) PushBatch(ctx context.Context, key string, values [][]byte) error {
	_, err := c.do(ctx, http.MethodPost, keyPath(key, "/push_batch"), valuesRequest{Values: nonNil(values)}, nil)
	return err
}

// Front returns the front value of a master key on the broker (GET /front). found is false when the
// broker has nothing to pop (204).
func (c *Client) Front(ctx context.Context) (key string, value []byte, found bool, err error) {
	var out struct {
		Key   string `json:"key"`
		Value []byte `json:"value"`
	}
	code, err := c.do(ctx, http.MethodGet, "/front", nil, &out)
	if err != nil {
		return "", nil, false, err
	}
	if code == http.StatusNoContent || out.Key == "" {
		return "", nil, false, nil
	}
	return out.Key, out.Value, true, nil
}

// Ack removes value from the front of a replica key (POST /key/:key/ack). A 409 StatusError means the
// replica's front does not match value (divergence).
func (c *Client) Ack(ctx context.Context, key string, value []byte) error {
	if value == nil {
		value = []byte{}
	}
	_, err := c.do(ctx, http.MethodPost, keyPath(key, "/ack"), valueRequest{Value: value}, nil)
	return err
}

// Export returns every value of key without removing them (POST /key/:key/export).
func (c *Client) Export(ctx context.Context, key string) ([][]byte, error) {
	var out struct {
		Values [][]byte `json:"values"`
	}
	if _, err := c.do(ctx, http.MethodPost, keyPath(key, "/export"), nil, &out); err != nil {
		return nil, err
	}
	return out.Values, nil
}

// Import creates key with values in one atomic step (POST /import). A 409 StatusError means it exists.
func (c *Client) Import(ctx context.Context, key string, isMaster bool, values [][]byte) error {
	_, err := c.do(ctx, http.MethodPost, "/import", importRequest{Key: key, IsMaster: isMaster, Values: nonNil(values)}, nil)
	return err
}

// do sends one request and decodes a 2xx JSON body into out when out is non-nil. It returns the HTTP
// status code. Non-2xx responses are returned as *StatusError.
func (c *Client) do(ctx context.Context, method, path string, in, out interface{}) (int, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, fmt.Errorf("encode request for %s: %w", path, err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Host+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}

	resp, err := c.httpc.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("read response for %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, &StatusError{
			Method:  method,
			Path:    path,
			Code:    resp.StatusCode,
			Message: errorMessage(data),
		}
	}
	if out != nil && resp.StatusCode != http.StatusNoContent && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response for %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}

// errorMessage extracts {"error": msg} from a broker error body, falling back to the raw text.
func errorMessage(data []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err == nil && body.Error != "" {
		return body.Error
	}
	msg := strings.TrimSpace(string(data))
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// keyPath builds /key/{key}{suffix} with the key escaped as one path segment.
func keyPath(key, suffix string) string {
	return "/key/" + url.PathEscape(key) + suffix
}

// nonNil replaces nil elements with empty values so they encode as "" rather than null.
func nonNil(values [][]byte) [][]byte {
	if values == nil {
		return [][]byte{}
	}
	for i := range values {
		if values[i] == nil {
			values[i] = []byte{}
		}
	}
	return values
}
