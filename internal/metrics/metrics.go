// Package metrics holds the coordinator's custom Prometheus metrics. They are registered once per process.
package metrics

import "github.com/prometheus/client_golang/prometheus"

var (
	// PushTotal counts successful push and push_batch requests.
	PushTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "zk_push_total",
		Help: "Successful push and push_batch requests.",
	})
	// PopTotal counts messages returned by pop.
	PopTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "zk_pop_total",
		Help: "Messages returned by pop.",
	})
	// ReplicaDivergenceTotal counts replica writes or acks that failed and were queued for repair.
	ReplicaDivergenceTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "zk_replica_divergence_total",
		Help: "Replica writes or acks that failed and were queued for repair.",
	})
	// BrokerHealthy is 1 while a broker is healthy and 0 otherwise.
	BrokerHealthy = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "zk_broker_healthy",
		Help: "Whether a broker is healthy (1) or not (0).",
	}, []string{"broker"})
	// RebalanceTotal counts completed key moves.
	RebalanceTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "zk_rebalance_total",
		Help: "Keys moved between brokers by the load balancer.",
	})
	// FailoverTotal counts completed broker failovers.
	FailoverTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "zk_failover_total",
		Help: "Completed failovers after a broker went down.",
	})
)

func init() {
	prometheus.MustRegister(
		PushTotal,
		PopTotal,
		ReplicaDivergenceTotal,
		BrokerHealthy,
		RebalanceTotal,
		FailoverTotal,
	)
}
