package zookeeper

import (
	"context"
	"database/sql"
	"net/http"

	"Zookeeper/internal/broker"
	"Zookeeper/internal/metrics"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// handlePop pops the front message of some master. It asks healthy brokers in rotating order for GET /front,
// which removes the message on the broker atomically. The replicas of that key are then acked with the same
// value. The master pop is at-most-once: if the coordinator dies between the pop and the response, the message
// is lost.
//
// Responses: 200 {"message":"ok","key","value"} when a message was popped, 204 when at least one broker
// answered that it is empty, 503 when no broker could be asked or all of them failed.
func (z *Zookeeper) handlePop(c *gin.Context) {
	ctx := c.Request.Context()
	empty := false
	for _, b := range z.popOrder() {
		key, value, found, err := b.Front(ctx)
		if err != nil {
			log.WithField("broker", b.Name).WithError(err).Warn("front request failed")
			continue
		}
		if !found {
			empty = true
			continue
		}
		if err := z.ackReplicas(ctx, key, value); err != nil {
			log.WithField("key", key).WithError(err).Warn("replica ack bookkeeping failed")
		}
		metrics.PopTotal.Inc()
		log.WithField("key", key).Debug("popped message")
		c.JSON(http.StatusOK, gin.H{"message": "ok", "key": key, "value": value})
		return
	}
	if empty {
		c.Status(http.StatusNoContent)
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no healthy broker answered pop"})
}

// popOrder returns the healthy brokers starting at a rotating position, so no broker is always polled first.
func (z *Zookeeper) popOrder() []*broker.Client {
	healthy := z.healthyBrokers()
	n := len(healthy)
	if n == 0 {
		return nil
	}
	start := int(z.popCursor.Add(1) % uint64(n))
	out := make([]*broker.Client, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, healthy[(start+i)%n])
	}
	return out
}

// ackReplicas removes the popped value from the front of every replica of key. A replica whose front does
// not match (409), that is unhealthy, or that errors is counted as divergence and queued for repair. None of
// these fail the pop.
func (z *Zookeeper) ackReplicas(ctx context.Context, key string, value []byte) error {
	return z.withKey(ctx, key, func(tx *sql.Tx) error {
		p, err := z.loadPlacement(ctx, tx, key)
		if err != nil {
			return err
		}
		for _, r := range p.replicas {
			if !r.Healthy() {
				z.markDivergent(ctx, tx, key, r, "replica unhealthy during pop")
				continue
			}
			if err := r.Ack(ctx, key, value); err != nil {
				z.markDivergent(ctx, tx, key, r, "ack failed: "+err.Error())
			}
		}
		return nil
	})
}
