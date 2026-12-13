# Go DCP MongoDB

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Trendyol/go-dcp-mongodb/badge)](https://scorecard.dev/viewer/?uri=github.com/Trendyol/go-dcp-mongodb) [![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Trendyol/go-dcp-mongodb/badges/coverage.json)](https://github.com/Trendyol/go-dcp-mongodb/actions/workflows/build.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/Trendyol/go-dcp-mongodb.svg)](https://pkg.go.dev/github.com/Trendyol/go-dcp-mongodb) [![Go Report Card](https://goreportcard.com/badge/github.com/Trendyol/go-dcp-mongodb)](https://goreportcard.com/report/github.com/Trendyol/go-dcp-mongodb)

Stream documents from Couchbase DCP to MongoDB in near real-time with [go-dcp](https://github.com/Trendyol/go-dcp) (`BatchConsumer`, at-least-once ack-gated checkpoints) and `go.mongodb.org/mongo-driver`.

## Features

* **Pipelined concurrent MongoDB writes** (`concurrentRequest: 4`, `maxBulkWriteOps: 1000`) with strict intra- and cross-batch per-`(collection, _id)` ordering (plus barriers for unkeyed raw models), optional same-key coalescing, and FIFO offset acknowledgment.
* **Fast JSON & Extended JSON mapping**: `DefaultMapper` decodes standard JSON with exact `int32`/`int64`/`float64` preservation (falling back automatically to `bson.UnmarshalExtJSON` for `$date`/`$oid` Extended JSON) and runs in parallel across micro-batches; customize via per-event `SetMapper` or batch-level `SetBatchMapper`.
* **Flexible write operations & shard key filters**: `Upsert`, `Update` (full replace or partial `$set`/`$inc` `UpdateOneModel`), `Insert`, `InsertOnly`, `Delete`, arbitrary `mongo.WriteModel` escape hatch, and nested dot-path `shardKeys` query filters.
* **Resilient retries & per-document isolation**: context-aware exponential backoff with `crypto/rand` jitter for transient MongoDB errors (primary step-downs, network/timeout errors, retryable write concern errors; ambiguous errors gated on idempotency), partial `BulkWriteException` handling, optional `bulk.SinkResponseHandler` (`OnSuccess`/`OnError`), and 15s bounded graceful shutdown (including bounded `Disconnect`).
* **TLS / mTLS & auth hardening**: smart `mongodb://` / `mongodb+srv://` URI normalization, TLS 1.2+ CA/client certs (`mongodb.tls.*`), `authSource`, `authMechanism`, `writeConcern`, `direct`, upfront validation, safe YAML `${ENV_VAR}` scalar expansion, and redacted password/URI logging.
* **Horizontal scaling & observability**: all `go-dcp` membership strategies (`Couchbase`, `KubernetesHa`, `Kubernetes StatefulSet`, `Static`), OpenTelemetry spans (`mongodb.flush`, `mongodb.bulk_write`), and 22 MongoDB-sink Prometheus metrics.

## Benchmarks

**31,591** `travel-sample` JSON docs (`1,145 B` avg, `34.5 MiB` total, `_default._default`), Couchbase `8.0.4` → MongoDB `8.0` (static membership, `100ms` ticker across all runs, collection dropped between runs, Ryzen 9 7945HX 16 vCPU, `Go 1.26.11`, non-`-race`). All rows are 5-run medians.

| Configuration (`prio` / `conc` / `batch` / `cp`) | Time | Throughput | Speedup vs. `v0.1.0` | Peak Heap |
|:---|:---:|:---:|:---:|:---:|
| Unmodified `v0.1.0` (`low` / `c1` / `1000`) | 6.191s | 5,103 /s | 1.00× | 159.6 MiB |
| Sync legacy settings (`low` / `c1` / `1000` / `manual`) | 4.168s | 7,579 /s | 1.49× | 58.8 MiB |
| Sync high priority (`high` / `c1` / `1000` / `auto`) | 4.151s | 7,610 /s | 1.49× | 58.9 MiB |
| **Default (`high` / `c4` / `1000` / `auto`)** | **1.133s** | **27,876 /s** | **5.46×** | **184.5 MiB** |
| Tuned (`high` / `c8` / `500` / `auto`) | **0.883s** | **35,762 /s** | **7.01×** | **171.1 MiB** |

> Sync mode is **1.49× faster** and cuts peak heap by **63%** (`58.8 MiB` vs. `159.6 MiB`) by removing per-event `sonic.Marshal` serialization and speeding up JSON decoding; default pipelining (`c4`) reaches **27,876 /s** (**5.46×**) and tuned batching (`c8` / `500`) reaches **35,762 /s** (**7.01×**) while preserving per-key ordering and ack-after-write durability.

## Quick Start

```go
package main

import (
	dcpmongodb "github.com/Trendyol/go-dcp-mongodb"
)

func main() {
	c, err := dcpmongodb.NewConnectorBuilder("config.yml").Build()
	if err != nil {
		panic(err)
	}
	defer c.Close()
	c.Start()
}
```

Examples: [Default Mapper](example/default-mapper/main.go) · [Simple](example/simple/main.go) · [Multi-Collection](example/multi-collection/main.go) · [Struct Config](example/struct-config/main.go) · [Custom Logger](example/simple-logger/main.go) · [Grafana & Prometheus](example/grafana)

**Builder options:** `SetMapper` · `SetBatchMapper` · `SetSinkResponseHandler` · `SetClient` · `SetMetadata` / `SetMetadataFunc` · `SetLogger` · `SetMetricCollectors` (plus `connector.GetBulk()`, `connector.GetMongoClient()`, and `connector.GetDcpClient()`).

> Use `mongodb.Raw{ID: id, Update: bson.M{"$set": ...}, Operation: mongodb.Upsert, Idempotent: true}` for partial `UpdateOne` writes or `mongodb.Raw{WriteModel: ...}` for custom `mongo.WriteModel` operations (non-idempotent operations such as `InsertOnly` or `$inc` updates are not retried on ambiguous network/timeout errors unless `Idempotent: true` is set). Implement `bulk.SinkResponseHandler` (`OnSuccess`, `OnError`, optional `OnInit`/`Close`) to isolate per-document `BulkWriteException` errors without aborting valid documents in the same batch (panic inside `OnError` to abort without acking).

## Configuration

See [go-dcp configuration](https://github.com/Trendyol/go-dcp#configuration) for DCP settings. YAML files support `${ENV_VAR}` scalar expansion. Checkpointing uses `go-dcp`'s default `checkpoint.type: "auto"` (`checkpoint.interval: 60s`) gated on `batch.Ack()`; set `checkpoint.type: "manual"` to commit synchronously after every flushed batch. Unset `dcp.config.priority` defaults to `"high"`.

### MongoDB (`mongodb.*`)

| Key | Type | Default | Description |
|:---|:---|:---|:---|
| `connection.uri` / `connection.database` | string | required | MongoDB URI (`mongodb://`, `mongodb+srv://`, or bare `host:port`) and target database. |
| `connection.username` / `connection.password` | string | | MongoDB credentials (`password` and embedded URI credentials redacted in logs). |
| `connection.authSource` / `connection.authMechanism` | string | `database` / `""` | Authentication database and optional mechanism (e.g. `SCRAM-SHA-256`, `MONGODB-X509`). |
| `connection.direct` | \*bool | `nil` | Optional direct single-host connection toggle. |
| `collectionMapping` / `collection` | map / string | required | Routes Couchbase collections (`scope.collection` > `collection` > fallback `collection`; overridden by `Raw.MongoCollection`). |
| `shardKeys` | []string | | Dot-path document fields appended to MongoDB query filters for sharded clusters. |
| `appName` / `ordered` | string / \*bool | `go-dcp-mongodb` / `false` | MongoDB client app name and `BulkWrite` ordered mode (same-`_id` ordering is preserved regardless). |
| `batch.messageCountLimit` / `batch.byteSizeLimit` | int / int\|string | `1000` / `10mb` | Max items (`1..1,000,000`) and estimated bytes (up to `1 GiB`) per DCP micro-batch. |
| `batch.tickerDuration` | duration | `1s` | Max wait before flushing a partial micro-batch. |
| `batch.concurrentRequest` | int | `4` | Max pipelined batch flushes in flight (`1..256`; `1` = synchronous). |
| `batch.maxBulkWriteOps` | int | `1000` | Max operations per MongoDB `BulkWrite` RPC (`1..100,000`). |
| `connectionPool` | object | `100` / `5` / `300000` | `maxPoolSize`, `minPoolSize`, and `maxIdleTimeMS`. |
| `timeouts` | object | `10000` / `30000` | `connectTimeoutMS`, `serverSelectionTimeoutMS`, `socketTimeoutMS`, and `bulkRequestTimeoutMS`. |
| `tls` | object | | `enable`, `caPath`, `certPath`, `keyPath`, `serverName`, `insecureSkipVerify` (TLS 1.2+ minimum). |
| `writeConcern` | object | | Optional `w` (`"majority"`, numeric, or tag), `journal`, and `wTimeoutMS`. |
| `retryPolicy` | object | `3` / `100ms` / `1s` | `maxRetries` (`-1` disables; max `100`), `minRetryDelay`, and `maxRetryDelay` (exponential backoff with `crypto/rand` jitter). |

## Metrics

All `go-dcp` metrics ([reference](https://github.com/Trendyol/go-dcp#exposed-metrics)) and `prometheus.DefaultGatherer` are exposed automatically on `/metrics` alongside 22 MongoDB-sink metrics (`cbgo_mongodb_connector_*`):

<details>
<summary>Show all 22 connector metrics</summary>

| Metric | Type | Labels | Description |
|:---|:---|:---|:---|
| `cbgo_mongodb_connector_update_operations_total` | Counter | `collection`, `status` | Total insert/replace/update operations (`success`, `error`). |
| `cbgo_mongodb_connector_delete_operations_total` | Counter | `collection`, `status` | Total delete operations (`success`, `error`). |
| `cbgo_mongodb_connector_latency_ms_current` | Gauge | — | Latest event-to-completion latency (ms). |
| `cbgo_mongodb_connector_bulk_request_process_latency_ms_current` | Gauge | — | Latest batch flush duration (ms). |
| `cbgo_mongodb_connector_bulk_request_size_current` | Gauge | — | Items in the latest batch flushed to MongoDB. |
| `cbgo_mongodb_connector_bulk_request_byte_size_current` | Gauge | — | Estimated payload bytes in the latest batch. |
| `cbgo_mongodb_connector_batch_flushes_total` | Counter | `status` | Completed batch flushes (`success`, `error`). |
| `cbgo_mongodb_connector_batch_duration_seconds` | Histogram | — | Batch flush duration (s). |
| `cbgo_mongodb_connector_batch_size` | Histogram | — | Batch item count distribution. |
| `cbgo_mongodb_connector_batch_bytes` | Histogram | — | Estimated batch payload size distribution (bytes). |
| `cbgo_mongodb_connector_write_total` | Counter | `collection`, `operation`, `status` | Executed writes (max 1000 `(collection, operation)` pairs, `__other__` overflow). |
| `cbgo_mongodb_connector_bulk_write_duration_seconds` | Histogram | — | Individual MongoDB `BulkWrite` RPC duration (s). |
| `cbgo_mongodb_connector_retried_writes_total` | Counter | — | Transient MongoDB bulk write retries. |
| `cbgo_mongodb_connector_write_errors_total` | Counter | `class` | Write errors by class (`timeout`, `network`, `primary_change`, `duplicate_key`, `write_concern`, `validation`, `auth`, `other`). |
| `cbgo_mongodb_connector_mapper_duration_seconds` | Histogram | — | Micro-batch mapper execution duration (s). |
| `cbgo_mongodb_connector_skipped_events_total` | Counter | — | DCP events mapped to zero MongoDB operations. |
| `cbgo_mongodb_connector_in_flight_batches` | Gauge | — | Current pipelined batches in flight. |
| `cbgo_mongodb_connector_in_flight_requests` | Gauge | — | Current concurrent MongoDB `BulkWrite` RPCs in flight. |
| `cbgo_mongodb_connector_pending_acks` | Gauge | — | Current FIFO DCP ack queue depth. |
| `cbgo_mongodb_connector_slot_waits_total` | Counter | — | Pipeline waits for a free batch slot or pending ack capacity. |
| `cbgo_mongodb_connector_key_conflict_waits_total` | Counter | — | Pipeline waits on an in-flight key conflict. |
| `cbgo_mongodb_connector_sink_handler_errors_total` | Counter | — | Write errors routed to `SinkResponseHandler.OnError`. |

</details>

## Development

```bash
make test              # Unit tests with -race
make lint              # golangci-lint v2.15.0 (root + test/integration)
make build-examples    # Build all 6 example modules
make compose           # Start Couchbase 8.0.4 + MongoDB 8.0
make test-integration  # Live E2E tests with -race
make compose-down      # Stop and remove containers/volumes
```

## Security · License

See [SECURITY.md](SECURITY.md). Released under the [MIT License](LICENSE).
