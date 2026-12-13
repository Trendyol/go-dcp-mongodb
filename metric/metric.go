package metric

import (
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp/helpers"
	"github.com/prometheus/client_golang/prometheus"
)

// PrometheusMetricsRecorder implements mongodb.MetricsRecorder with per-instance Prometheus collectors
// (without registering globally on prometheus.DefaultRegisterer to avoid duplicate metric collisions).
type PrometheusMetricsRecorder struct {
	updateCounter                  *prometheus.CounterVec
	deleteCounter                  *prometheus.CounterVec
	processLatencyGauge            prometheus.Gauge
	bulkRequestProcessLatencyGauge prometheus.Gauge
}

// NewMetricsRecorder creates an isolated PrometheusMetricsRecorder instance.
func NewMetricsRecorder() mongodb.MetricsRecorder {
	return &PrometheusMetricsRecorder{
		updateCounter: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: prometheus.BuildFQName(helpers.Name, "mongodb_connector_update_operations", "total"),
				Help: "The total number of update operations",
			},
			[]string{labelCollection, labelStatus},
		),
		deleteCounter: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Name: prometheus.BuildFQName(helpers.Name, "mongodb_connector_delete_operations", "total"),
				Help: "The total number of delete operations",
			},
			[]string{labelCollection, labelStatus},
		),
		processLatencyGauge: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: prometheus.BuildFQName(helpers.Name, "mongodb_connector_latency_ms", "current"),
				Help: "Process latency in milliseconds",
			},
		),
		bulkRequestProcessLatencyGauge: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Name: prometheus.BuildFQName(helpers.Name, "mongodb_connector_bulk_request_process_latency_ms", "current"),
				Help: "Bulk request process latency in milliseconds",
			},
		),
	}
}

func (m *PrometheusMetricsRecorder) RecordUpdateSuccess(collection string, count int64) {
	if count > 0 {
		m.updateCounter.WithLabelValues(collection, "success").Add(float64(count))
	}
}

func (m *PrometheusMetricsRecorder) RecordUpdateError(collection string, count int64) {
	if count > 0 {
		m.updateCounter.WithLabelValues(collection, "error").Add(float64(count))
	}
}

func (m *PrometheusMetricsRecorder) RecordDeleteSuccess(collection string, count int64) {
	if count > 0 {
		m.deleteCounter.WithLabelValues(collection, "success").Add(float64(count))
	}
}

func (m *PrometheusMetricsRecorder) RecordDeleteError(collection string, count int64) {
	if count > 0 {
		m.deleteCounter.WithLabelValues(collection, "error").Add(float64(count))
	}
}

func (m *PrometheusMetricsRecorder) RecordProcessLatency(latencyMs int64) {
	m.processLatencyGauge.Set(float64(latencyMs))
}

func (m *PrometheusMetricsRecorder) RecordBulkRequestProcessLatency(latencyMs int64) {
	m.bulkRequestProcessLatencyGauge.Set(float64(latencyMs))
}

// Describe implements prometheus.Collector.
func (m *PrometheusMetricsRecorder) Describe(ch chan<- *prometheus.Desc) {
	m.updateCounter.Describe(ch)
	m.deleteCounter.Describe(ch)
	m.processLatencyGauge.Describe(ch)
	m.bulkRequestProcessLatencyGauge.Describe(ch)
}

// Collect implements prometheus.Collector.
func (m *PrometheusMetricsRecorder) Collect(ch chan<- prometheus.Metric) {
	m.updateCounter.Collect(ch)
	m.deleteCounter.Collect(ch)
	m.processLatencyGauge.Collect(ch)
	m.bulkRequestProcessLatencyGauge.Collect(ch)
}
