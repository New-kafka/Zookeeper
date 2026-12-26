package zookeeper

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// fakeQueue is one key held by a fake broker.
type fakeQueue struct {
	master bool
	values [][]byte
}

// fakeBroker is an in-memory stand-in for a Broker. It implements the part of the Broker contract that
// Zookeeper uses, with the same status codes.
type fakeBroker struct {
	srv           *httptest.Server
	mu            sync.Mutex
	down          bool
	failDeletes   int  // the next this many DELETE /key/:key requests fail with 500
	failSetMaster bool // every set_master request fails with 500
	queues        map[string]*fakeQueue
}

func newFakeBroker(t *testing.T) *fakeBroker {
	t.Helper()
	fb := &fakeBroker{queues: map[string]*fakeQueue{}}
	fb.srv = httptest.NewServer(http.HandlerFunc(fb.serveHTTP))
	t.Cleanup(fb.srv.Close)
	return fb
}

// setDown makes every request, including the health check, fail with 503.
func (fb *fakeBroker) setDown(down bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.down = down
}

// failNextDeletes makes the next n key deletes fail with 500.
func (fb *fakeBroker) failNextDeletes(n int) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.failDeletes = n
}

// setFailSetMaster makes every set_master request fail with 500 while on is true.
func (fb *fakeBroker) setFailSetMaster(on bool) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.failSetMaster = on
}

// put creates key directly on the fake, bypassing the coordinator.
func (fb *fakeBroker) put(key string, master bool, values ...[]byte) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.queues[key] = &fakeQueue{master: master, values: values}
}

// isMaster reports whether key exists on the fake with its master flag set.
func (fb *fakeBroker) isMaster(key string) bool {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	q, ok := fb.queues[key]
	return ok && q.master
}

// depth returns the number of values held for key, or -1 if the key is absent.
func (fb *fakeBroker) depth(key string) int {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if q, ok := fb.queues[key]; ok {
		return len(q.values)
	}
	return -1
}

func (fb *fakeBroker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.down {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "down"})
		return
	}
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/healthz":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && path == "/front":
		fb.front(w)
	case r.Method == http.MethodGet && path == "/keys":
		fb.listKeys(w)
	case r.Method == http.MethodPost && path == "/key":
		var req struct {
			Key      string `json:"key"`
			IsMaster bool   `json:"isMaster"`
		}
		if !decode(w, r, &req) {
			return
		}
		fb.create(w, req.Key, req.IsMaster, nil)
	case r.Method == http.MethodPost && path == "/import":
		var req struct {
			Key      string   `json:"key"`
			IsMaster bool     `json:"isMaster"`
			Values   [][]byte `json:"values"`
		}
		if !decode(w, r, &req) {
			return
		}
		fb.create(w, req.Key, req.IsMaster, req.Values)
	case strings.HasPrefix(path, "/key/"):
		parts := strings.SplitN(strings.TrimPrefix(path, "/key/"), "/", 2)
		action := ""
		if len(parts) == 2 {
			action = parts[1]
		}
		fb.keyAction(w, r, parts[0], action)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

func (fb *fakeBroker) create(w http.ResponseWriter, key string, isMaster bool, values [][]byte) {
	if _, ok := fb.queues[key]; ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "key already exists"})
		return
	}
	fb.queues[key] = &fakeQueue{master: isMaster, values: values}
	writeJSON(w, http.StatusOK, map[string]string{"message": "created"})
}

func (fb *fakeBroker) front(w http.ResponseWriter) {
	keys := make([]string, 0, len(fb.queues))
	for k := range fb.queues {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		q := fb.queues[k]
		if !q.master || len(q.values) == 0 {
			continue
		}
		v := q.values[0]
		q.values = q.values[1:]
		writeJSON(w, http.StatusOK, map[string]interface{}{"key": k, "value": v})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (fb *fakeBroker) listKeys(w http.ResponseWriter) {
	out := []map[string]interface{}{}
	for k, q := range fb.queues {
		out = append(out, map[string]interface{}{"key": k, "isMaster": q.master, "depth": len(q.values)})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"keys": out})
}

func (fb *fakeBroker) keyAction(w http.ResponseWriter, r *http.Request, key, action string) {
	if r.Method == http.MethodDelete && action == "" {
		if fb.failDeletes > 0 {
			fb.failDeletes--
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "injected delete failure"})
			return
		}
		if _, ok := fb.queues[key]; !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such key"})
			return
		}
		delete(fb.queues, key)
		writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
		return
	}
	q, ok := fb.queues[key]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such key"})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	switch action {
	case "push":
		var req struct {
			Value []byte `json:"value"`
		}
		if !decode(w, r, &req) {
			return
		}
		q.values = append(q.values, req.Value)
		writeJSON(w, http.StatusOK, map[string]string{"message": "ok"})
	case "push_batch":
		var req struct {
			Values [][]byte `json:"values"`
		}
		if !decode(w, r, &req) {
			return
		}
		q.values = append(q.values, req.Values...)
		writeJSON(w, http.StatusOK, map[string]int{"count": len(req.Values)})
	case "ack":
		var req struct {
			Value []byte `json:"value"`
		}
		if !decode(w, r, &req) {
			return
		}
		if len(q.values) == 0 || !bytes.Equal(q.values[0], req.Value) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "front mismatch or empty"})
			return
		}
		q.values = q.values[1:]
		writeJSON(w, http.StatusOK, map[string]string{"message": "ok"})
	case "export":
		writeJSON(w, http.StatusOK, map[string]interface{}{"values": q.values})
	case "set_master":
		var req struct {
			MasterStatus bool `json:"masterStatus"`
		}
		if !decode(w, r, &req) {
			return
		}
		if fb.failSetMaster {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "injected set_master failure"})
			return
		}
		q.master = req.MasterStatus
		writeJSON(w, http.StatusOK, map[string]string{"message": "ok"})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown action"})
	}
}

func decode(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
