package zookeeper

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"time"

	"Zookeeper/internal/broker"
	"Zookeeper/internal/metrics"
	"Zookeeper/internal/routes"
	"Zookeeper/internal/types"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	ginprometheus "github.com/zsais/go-gin-prometheus"
)

// ginMetrics registers gin request metrics and serves /metrics. The library registers with the default
// Prometheus registry and panics on a second registration, so it is created once per process.
var ginMetrics = ginprometheus.NewPrometheus("gin")

// Router builds the HTTP handler.
//
// /push, /push_batch, /pop, /queues and /brokers require X-API-Key when api_key is configured.
// The health check path and /metrics are always open.
func (z *Zookeeper) Router() http.Handler {
	engine := gin.New()
	engine.Use(gin.Recovery())
	ginMetrics.Use(engine)

	auth := z.requireAPIKey()
	engine.GET(z.cfg.HealthCheckPath, z.handleHealthz)
	engine.POST(routes.Push, auth, z.handlePush)
	engine.POST(routes.PushBatch, auth, z.handlePushBatch)
	engine.POST(routes.Pop, auth, z.handlePop)
	engine.GET(routes.Queues, auth, z.handleQueues)
	engine.GET(routes.Brokers, auth, z.handleBrokers)
	return engine
}

// requireAPIKey rejects requests without the configured X-API-Key. With no api_key configured it allows all.
func (z *Zookeeper) requireAPIKey() gin.HandlerFunc {
	return func(c *gin.Context) {
		if z.cfg.APIKey == "" {
			c.Next()
			return
		}
		got := c.GetHeader("X-API-Key")
		if subtle.ConstantTimeCompare([]byte(got), []byte(z.cfg.APIKey)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid X-API-Key"})
			return
		}
		c.Next()
	}
}

// handleHealthz reports 200 when the placement database answers a ping, 503 otherwise.
func (z *Zookeeper) handleHealthz(c *gin.Context) {
	if z.db == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database not configured"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	if err := z.db.PingContext(ctx); err != nil {
		log.WithError(err).Warn("health check: database ping failed")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "database unreachable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "ok"})
}

// handlePush: POST /push {"key","value"}. Value may be empty.
func (z *Zookeeper) handlePush(c *gin.Context) {
	var req types.Element
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	if req.Key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key is required"})
		return
	}
	if req.Value == nil {
		req.Value = []byte{}
	}
	key, value := req.Key, req.Value
	err := z.write(c.Request.Context(), key, func(ctx context.Context, b *broker.Client) error {
		return b.Push(ctx, key, value)
	})
	if err != nil {
		writeFailed(c, err)
		return
	}
	metrics.PushTotal.Inc()
	c.JSON(http.StatusOK, gin.H{"message": "ok"})
}

// handlePushBatch: POST /push_batch {"key","values":[...]}. All values go to the master in one broker call.
func (z *Zookeeper) handlePushBatch(c *gin.Context) {
	var req types.PushBatchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	if req.Key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "key is required"})
		return
	}
	if len(req.Values) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "values must not be empty"})
		return
	}
	for i := range req.Values {
		if req.Values[i] == nil {
			req.Values[i] = []byte{}
		}
	}
	key, values := req.Key, req.Values
	err := z.write(c.Request.Context(), key, func(ctx context.Context, b *broker.Client) error {
		return b.PushBatch(ctx, key, values)
	})
	if err != nil {
		writeFailed(c, err)
		return
	}
	metrics.PushTotal.Inc()
	c.JSON(http.StatusOK, gin.H{"message": "ok", "count": len(values)})
}

// handleQueues: GET /queues lists every placement row.
func (z *Zookeeper) handleQueues(c *gin.Context) {
	rows, err := z.db.QueryContext(c.Request.Context(),
		"SELECT queue, broker, COALESCE(is_master, false) FROM queues ORDER BY queue, broker")
	if err != nil {
		writeFailed(c, err)
		return
	}
	defer rows.Close()

	out := []types.QueueRow{}
	for rows.Next() {
		var row types.QueueRow
		if err := rows.Scan(&row.Queue, &row.Broker, &row.IsMaster); err != nil {
			writeFailed(c, err)
			return
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		writeFailed(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"queues": out})
}

// handleBrokers: GET /brokers reports health, latency and consecutive failures per broker.
func (z *Zookeeper) handleBrokers(c *gin.Context) {
	out := make([]broker.Status, 0, len(z.brokers))
	for _, b := range z.brokers {
		out = append(out, b.Snapshot())
	}
	c.JSON(http.StatusOK, gin.H{"brokers": out})
}

// writeFailed maps an error to a response. Quorum and master problems are 503; everything else is 500.
// Error text carries key and broker names only, never payloads.
func writeFailed(c *gin.Context, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, errInsufficientBrokers) || errors.Is(err, errMasterUnavailable) {
		status = http.StatusServiceUnavailable
	}
	log.WithError(err).Warn("request failed")
	c.JSON(status, gin.H{"error": err.Error()})
}
