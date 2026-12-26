# Zookeeper

The coordinator for the new-kafka cluster. It is a Go HTTP service that routes writes and pops to Brokers.
It keeps a placement table (`queues`) in PostgreSQL that records, for each key, which broker is its master
and which brokers hold its replicas. It also runs health checks, failover, rebalancing and replica repair.

Note: this is not Apache ZooKeeper. It is a router and coordinator.

```
client -> Zookeeper (/push, /push_batch, /pop) -> Broker(s) (/key/:key/push, /front, ...) -> Postgres
```

## Build and run

```sh
make build                  # bin/zookeeper
make test                   # unit tests (DB test is skipped without TEST_DATABASE_URL)
make vet
TEST_DATABASE_URL='postgres://...' make test   # also runs the end-to-end DB test
```

The binary reads `./config/config.yml`. Start from `config/sample-config.yml`. Startup fails with a message
listing every invalid field.

## Public API

All errors are JSON `{"error": "..."}`. Binary values are base64 in JSON.

| Method | Path | Auth | Request | Responses |
|---|---|---|---|---|
| POST | `/push` | yes | `{"key","value"}` | 200 `{"message":"ok"}`, 400, 401, 500, 503 |
| POST | `/push_batch` | yes | `{"key","values":[...]}` | 200 `{"message":"ok","count":n}`, 400, 401, 500, 503 |
| POST | `/pop` | yes | none | 200 `{"message":"ok","key","value"}`, 204 (empty), 401, 503 |
| GET | `/queues` | yes | none | 200 `{"queues":[{"queue","broker","is_master"}]}` |
| GET | `/brokers` | yes | none | 200 `{"brokers":[{"name","host","healthy","latency_ms","consecutive_failures","last_error"}]}` |
| GET | `/healthz` (configurable path) | no | none | 200 `{"message":"ok"}` when the database answers, else 503 |
| GET | `/metrics` | no | none | Prometheus text format |

- `value` may be empty.
- `/pop` returns 204 with no body when the queue is empty. It returns 503 when no healthy broker could be asked.
- A key is assigned to brokers the first time it is written.

### Authentication

If `api_key` is set (or env `ZK_API_KEY`), every request to `/push`, `/push_batch`, `/pop`, `/queues` and
`/brokers` must send `X-API-Key: <key>`. Otherwise it gets 401. `/healthz` and `/metrics` are always open.
The comparison is constant-time.

Zookeeper sends `X-API-Key` with `broker_api_key` (or env `ZK_BROKER_API_KEY`) on every broker request.

## Configuration

| Key | Default | Meaning |
|---|---|---|
| `port` | 8000 | HTTP listen port |
| `log_level` | info | `debug`, `info`, `warn`, `error` |
| `health_check_path` | /healthz | Health route |
| `replica` | 1 | Copies per key (master plus `replica - 1` replicas). Must be between 1 and the number of brokers |
| `broker_health_check_interval` | 10s | Health-check period per broker. Also the leader's repair period |
| `broker_request_timeout` | 5s | Timeout for every broker request |
| `broker_failure_threshold` | 3 | Consecutive failed checks before a broker is unhealthy |
| `auto_scaling_interval` | 15s | Leader's rebalance period |
| `scale_factor` | 2 | Move a key only if slowest latency > scale_factor x fastest |
| `allow_rejoin_cleanup` | false | When true, the leader deletes copies a rejoined broker holds that the placement table does not assign to it. Off by default: nothing is deleted automatically (see Failover) |
| `api_key` | "" | Protects the public routes. Env `ZK_API_KEY` overrides |
| `broker_api_key` | "" | Sent to brokers as `X-API-Key`. Env `ZK_BROKER_API_KEY` overrides |
| `brokers` | required | List of `{name, host}`. `host` is the broker base URL, `http(s)://host:port` |
| `postgres` | required | `host`, `port`, `user`, `password`, `dbname`, `sslmode` (default `disable`) |

Validation rejects: replica < 1 or > broker count, non-positive intervals or timeouts, scale_factor < 1,
threshold < 1, no brokers, duplicate or empty broker names, hosts that are not http(s) URLs, and missing
postgres host, port, user or dbname.

## Metrics

| Metric | Type | Meaning |
|---|---|---|
| `zk_push_total` | counter | Successful push and push_batch requests |
| `zk_pop_total` | counter | Messages returned by pop |
| `zk_replica_divergence_total` | counter | Replica writes or acks that failed (or 409) and were queued for repair |
| `zk_broker_healthy{broker}` | gauge | 1 healthy, 0 unhealthy |
| `zk_rebalance_total` | counter | Keys moved by the load balancer |
| `zk_failover_total` | counter | Completed failovers |
| `gin_*` | | Request metrics from go-gin-prometheus |

## Consistency semantics

**Writes (push, push_batch)**
- Quorum check first. If fewer than `replica` brokers are healthy, the request gets 503 and nothing is written.
- The master is written first. It defines the order of the key. If it fails, the request fails with 500. An
  unhealthy master gives 503. Nothing is reported as written unless the master accepted it.
- Each replica is written after the master. A replica that fails or is unhealthy does not fail the request.
  Its key is queued in `replica_repairs`, `zk_replica_divergence_total` is incremented, and the leader resyncs
  it (export from master, delete the replica copy, import).
- Writes to the same key are serialised in-process and by a PostgreSQL transaction advisory lock, so they
  do not interleave with a migration, a failover or another instance's assignment.
- Known gap: the replica repair entry is written in the same transaction as the request. If the commit fails
  after the master accepted the value, the client gets 500 and may retry, which can duplicate the value on the
  master. Retries are not idempotent.

**Pop**
- Pop takes the front of a master through `GET /front` on a healthy broker. The broker removes it atomically.
  The brokers are polled in rotating order.
- Then each replica of that key gets `POST /key/:key/ack` with the same value. A 409 (front mismatch) or any
  other failure is counted in `zk_replica_divergence_total`, the replica is queued for repair, and the pop still
  succeeds.
- **At-most-once for the master.** The message is removed from the master before the response is sent. If the
  coordinator crashes after the pop and before the response, the message is lost. Replicas are reconciled
  after the fact.
- A pop that races a rebalance of the same key can redeliver one message (see limits).

**Failover**
- A broker is unhealthy after `broker_failure_threshold` consecutive failed checks and healthy again after one
  success. Unhealthy brokers receive no traffic.
- On the transition to unhealthy, the leader runs failover once. If it fails, it is retried on every check
  while the broker stays unhealthy.
- Failover handles each key on its own, under the key lock, reading placement inside the lock. For a key whose
  master was on the dead broker, it promotes the healthy replica with the most depth (fallback: lowest latency).
  Replicas with a pending `replica_repairs` row are stale (they missed writes) and are never promoted. If no fresh,
  healthy replica is left, the key is not promoted: its dead row stays for the next attempt. The dead master row is
  deleted before the new master row is set, because the partial unique index allows only one master per key.
  The dead broker's placement and repair rows are removed per key, and only where they still name the dead
  broker. The replication factor is then restored on other healthy brokers.
- A key that fails does not stop the others. The failover error names every failed key and the failover is
  retried on the next check.
- When a broker rejoins, copies it still holds are removed only when `allow_rejoin_cleanup` is true. With the flag
  on, the leader deletes each copy the placement table does not assign to the broker, after a check under the key
  lock. It refuses, logs an error and deletes nothing when the placement records no keys for that broker while it
  holds some, or when it holds more than `2 * recorded + 10` keys (this points at an empty, reset or old placement
  table). With the flag off (the default) no copies are deleted. Those copies can still be `is_master` on that
  broker, and pop serves masters, so they can produce duplicate messages. Remove them by hand, or enable the flag.

**Rebalancing**
- The leader moves one key at a time from the slowest healthy broker to the fastest, when the latency ratio
  exceeds `scale_factor`.
- Order: export from source (read-only), import into target, flip the placement row in a transaction, then
  delete the source copy. If the import or the transaction fails, the target copy is removed and the source is
  unchanged. A source delete is retried 3 times with backoff. If it still fails, the source copy is demoted
  (`set_master` false, which must succeed) and recorded in `stale_copies`. The same applies to rollback deletes.
  Each repair pass drains `stale_copies` under the key lock: a copy the placement table still assigns to its broker
  keeps its master flag aligned with the placement, and any other copy is demoted and deleted. A record is removed
  only after its copy is handled. If the placement table cannot be read during a move, both copies are quarantined
  this way, so the drain decides which one stays.

**Leader election**
- A PostgreSQL session-level advisory lock (fixed id) on a dedicated connection. Only the leader runs rebalancing,
  failover, rejoin cleanup and repair. Every instance runs health checks. The lock is released when the session
  ends, so a crashed leader frees it. Instances retry each interval.

## Startup and shutdown

- The schema (`queues`, a partial unique index `queues_one_master`, `replica_repairs` and `stale_copies`) is created
  if missing. `stale_copies` is additive: existing deployments get it on the next start.
- One synchronous health check runs per broker before the HTTP server starts.
- SIGINT or SIGTERM stops the loops and drains HTTP (15s).

## Known limits

- **Replication is asynchronous.** A replica can miss a write (it is queued for repair). Reads of a replica
  before repair can differ from the master. Failover can lose the messages that were in a replica but not yet on
  the master (the replica with the most depth is preferred to limit this).
- **Pop is at-most-once** (see above).
- **Pushes are not idempotent.** There is no message id or dedup, so a client retry after a 500 can duplicate.
- **Migration race.** A pop taken from the old master after the target's copy was exported, but before the source
  copy is removed, is delivered again from the target. This is a duplicate, not a loss.
- **Orphans.** A copy that cannot be deleted is demoted and queued in `stale_copies`. It is removed once its broker
  is reachable. A copy on a broker that is down stays until then. Rejoined brokers keep their copies unless
  `allow_rejoin_cleanup` is on. Look for these in the logs and in `stale_copies`.
- **Replication restore is retried, not guaranteed.** If there are fewer healthy brokers than `replica`, keys stay
  under-replicated and the leader logs a warning on every repair pass.
- **Load signal is noisy.** Rebalancing uses health-check latency, which measures a broker's `/healthz` round trip,
  not queue depth.
- **Single database.** Placement lives in one PostgreSQL. Its availability limits the coordinator.
- **Per-key lock map grows** with the number of distinct keys seen.
- **TLS.** Set `postgres.sslmode` to `require` or better in production. The HTTP listeners are plain HTTP. Put
  them behind a private network or a TLS proxy.
- **Tests.** Unit tests run without any external service. The end-to-end test needs PostgreSQL and only runs
  when `TEST_DATABASE_URL` is set. Use a disposable database for it.
