package metric

import (
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
	"github.com/Trendyol/go-dcp/helpers"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	labelCollection = "collection"
	labelStatus     = "status"
)

// Collector exports MongoDB connector Prometheus metrics without duplicating go-dcp metrics.
type Collector struct {
	bulk *bulk.Bulk

	// Legacy metrics preserved for backward compatibility.
	updateOperationsTotal     *prometheus.Desc
	deleteOperationsTotal     *prometheus.Desc
	processLatency            *prometheus.Desc
	bulkRequestProcessLatency *prometheus.Desc

	// Extended MongoDB sink metrics.
	bulkRequestSize       *prometheus.Desc
	bulkRequestByteSize   *prometheus.Desc
	batchFlushesTotal     *prometheus.Desc
	batchDuration         *prometheus.Desc
	batchSize             *prometheus.Desc
	batchBytes            *prometheus.Desc
	writeTotal            *prometheus.Desc
	bulkWriteDuration     *prometheus.Desc
	retriedWritesTotal    *prometheus.Desc
	writeErrorsTotal      *prometheus.Desc
	mapperDuration        *prometheus.Desc
	skippedEventsTotal    *prometheus.Desc
	inFlightBatches       *prometheus.Desc
	inFlightRequests      *prometheus.Desc
	pendingAcks           *prometheus.Desc
	slotWaitsTotal        *prometheus.Desc
	keyConflictWaitsTotal *prometheus.Desc
	sinkHandlerErrors     *prometheus.Desc
}

func desc(name, help string, labels []string) *prometheus.Desc {
	return prometheus.NewDesc(
		prometheus.BuildFQName(helpers.Name, "mongodb_connector", name),
		help,
		labels,
		nil,
	)
}

// NewMetricCollector returns a Prometheus Collector backed by the given MongoDB Bulk processor.
func NewMetricCollector(b *bulk.Bulk) *Collector {
	return &Collector{
		bulk: b,

		updateOperationsTotal: prometheus.NewDesc(
			prometheus.BuildFQName(helpers.Name, "mongodb_connector_update_operations", "total"),
			"The total number of update operations",
			[]string{labelCollection, labelStatus},
			nil,
		),
		deleteOperationsTotal: prometheus.NewDesc(
			prometheus.BuildFQName(helpers.Name, "mongodb_connector_delete_operations", "total"),
			"The total number of delete operations",
			[]string{labelCollection, labelStatus},
			nil,
		),
		processLatency: prometheus.NewDesc(
			prometheus.BuildFQName(helpers.Name, "mongodb_connector_latency_ms", "current"),
			"Process latency in milliseconds",
			nil,
			nil,
		),
		bulkRequestProcessLatency: prometheus.NewDesc(
			prometheus.BuildFQName(helpers.Name, "mongodb_connector_bulk_request_process_latency_ms", "current"),
			"Bulk request process latency in milliseconds",
			nil,
			nil,
		),

		bulkRequestSize: desc("bulk_request_size_current",
			"Number of items in the latest MongoDB batch flush.", nil),
		bulkRequestByteSize: desc("bulk_request_byte_size_current",
			"Estimated payload bytes in the latest MongoDB batch flush.", nil),
		batchFlushesTotal: desc("batch_flushes_total",
			"Total number of MongoDB batch flushes by status.", []string{labelStatus}),
		batchDuration: desc("batch_duration_seconds",
			"Duration of MongoDB batch flushes in seconds.", nil),
		batchSize: desc("batch_size",
			"Distribution of MongoDB batch sizes in items.", nil),
		batchBytes: desc("batch_bytes",
			"Distribution of estimated MongoDB batch payload bytes.", nil),
		writeTotal: desc("write_total",
			"Total number of MongoDB write operations by collection, operation, and status.",
			[]string{labelCollection, "operation", labelStatus}),
		bulkWriteDuration: desc("bulk_write_duration_seconds",
			"Duration of individual MongoDB BulkWrite RPCs in seconds.", nil),
		retriedWritesTotal: desc("retried_writes_total",
			"Total number of transient MongoDB bulk write retries.", nil),
		writeErrorsTotal: desc("write_errors_total",
			"Total number of MongoDB write errors by error class.", []string{"class"}),
		mapperDuration: desc("mapper_duration_seconds",
			"Duration spent mapping DCP events into MongoDB models in seconds.", nil),
		skippedEventsTotal: desc("skipped_events_total",
			"Total number of DCP events mapped to zero MongoDB operations.", nil),
		inFlightBatches: desc("in_flight_batches",
			"Current number of pipelined MongoDB batches in flight.", nil),
		inFlightRequests: desc("in_flight_requests",
			"Current number of concurrent MongoDB BulkWrite RPCs in flight.", nil),
		pendingAcks: desc("pending_acks",
			"Current number of completed or in-flight batches awaiting FIFO DCP ack.", nil),
		slotWaitsTotal: desc("slot_waits_total",
			"Total number of times batch submission waited for a free pipeline slot.", nil),
		keyConflictWaitsTotal: desc("key_conflict_waits_total",
			"Total number of times batch submission waited for an in-flight key conflict.", nil),
		sinkHandlerErrors: desc("sink_handler_errors_total",
			"Total number of write errors routed to SinkResponseHandler.OnError.", nil),
	}
}

func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.updateOperationsTotal
	ch <- c.deleteOperationsTotal
	ch <- c.processLatency
	ch <- c.bulkRequestProcessLatency
	ch <- c.bulkRequestSize
	ch <- c.bulkRequestByteSize
	ch <- c.batchFlushesTotal
	ch <- c.batchDuration
	ch <- c.batchSize
	ch <- c.batchBytes
	ch <- c.writeTotal
	ch <- c.bulkWriteDuration
	ch <- c.retriedWritesTotal
	ch <- c.writeErrorsTotal
	ch <- c.mapperDuration
	ch <- c.skippedEventsTotal
	ch <- c.inFlightBatches
	ch <- c.inFlightRequests
	ch <- c.pendingAcks
	ch <- c.slotWaitsTotal
	ch <- c.keyConflictWaitsTotal
	ch <- c.sinkHandlerErrors
}

func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	snap := c.bulk.SnapshotMetrics()

	for k, v := range snap.UpdateOpsByCollectionStatus {
		ch <- prometheus.MustNewConstMetric(c.updateOperationsTotal, prometheus.CounterValue, float64(v), k.Collection, k.Status)
	}
	for k, v := range snap.DeleteOpsByCollectionStatus {
		ch <- prometheus.MustNewConstMetric(c.deleteOperationsTotal, prometheus.CounterValue, float64(v), k.Collection, k.Status)
	}

	ch <- prometheus.MustNewConstMetric(c.processLatency, prometheus.GaugeValue, float64(snap.ProcessLatencyMs))
	ch <- prometheus.MustNewConstMetric(c.bulkRequestProcessLatency, prometheus.GaugeValue, float64(snap.BulkRequestProcessLatencyMs))
	ch <- prometheus.MustNewConstMetric(c.bulkRequestSize, prometheus.GaugeValue, float64(snap.BulkRequestSize))
	ch <- prometheus.MustNewConstMetric(c.bulkRequestByteSize, prometheus.GaugeValue, float64(snap.BulkRequestByteSize))

	ch <- prometheus.MustNewConstMetric(c.batchFlushesTotal, prometheus.CounterValue, float64(snap.BatchFlushesSuccess), "success")
	ch <- prometheus.MustNewConstMetric(c.batchFlushesTotal, prometheus.CounterValue, float64(snap.BatchFlushesError), "error")

	ch <- prometheus.MustNewConstHistogram(c.batchDuration, snap.BatchDuration.Count, snap.BatchDuration.Sum, snap.BatchDuration.Buckets)
	ch <- prometheus.MustNewConstHistogram(c.batchSize, snap.BatchSize.Count, snap.BatchSize.Sum, snap.BatchSize.Buckets)
	ch <- prometheus.MustNewConstHistogram(c.batchBytes, snap.BatchBytes.Count, snap.BatchBytes.Sum, snap.BatchBytes.Buckets)
	ch <- prometheus.MustNewConstHistogram(
		c.bulkWriteDuration, snap.BulkWriteDuration.Count, snap.BulkWriteDuration.Sum, snap.BulkWriteDuration.Buckets,
	)
	ch <- prometheus.MustNewConstHistogram(
		c.mapperDuration, snap.MapperDuration.Count, snap.MapperDuration.Sum, snap.MapperDuration.Buckets,
	)

	for k, v := range snap.WritesByCollectionOp {
		ch <- prometheus.MustNewConstMetric(c.writeTotal, prometheus.CounterValue, float64(v), k.Collection, k.Operation, k.Status)
	}

	ch <- prometheus.MustNewConstMetric(c.retriedWritesTotal, prometheus.CounterValue, float64(snap.RetriedWritesTotal))
	for _, class := range []string{
		"timeout", "network", "primary_change", "duplicate_key", "write_concern", "validation", "auth", "other",
	} {
		ch <- prometheus.MustNewConstMetric(c.writeErrorsTotal, prometheus.CounterValue, float64(snap.WriteErrorsByClass[class]), class)
	}

	ch <- prometheus.MustNewConstMetric(c.skippedEventsTotal, prometheus.CounterValue, float64(snap.SkippedEventsTotal))
	ch <- prometheus.MustNewConstMetric(c.inFlightBatches, prometheus.GaugeValue, float64(snap.InFlightBatches))
	ch <- prometheus.MustNewConstMetric(c.inFlightRequests, prometheus.GaugeValue, float64(snap.InFlightRequests))
	ch <- prometheus.MustNewConstMetric(c.pendingAcks, prometheus.GaugeValue, float64(snap.PendingAcks))
	ch <- prometheus.MustNewConstMetric(c.slotWaitsTotal, prometheus.CounterValue, float64(snap.SlotWaitsTotal))
	ch <- prometheus.MustNewConstMetric(c.keyConflictWaitsTotal, prometheus.CounterValue, float64(snap.KeyConflictWaitsTotal))
	ch <- prometheus.MustNewConstMetric(c.sinkHandlerErrors, prometheus.CounterValue, float64(snap.SinkHandlerErrorsTotal))
}
