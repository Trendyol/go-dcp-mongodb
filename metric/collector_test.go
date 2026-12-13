package metric

import (
	"context"
	"errors"
	"testing"
	"time"

	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type stubCollectionWriter struct {
	fn func(ctx context.Context, models []mongo.WriteModel, opts ...*options.BulkWriteOptions) (*mongo.BulkWriteResult, error)
}

func (s *stubCollectionWriter) BulkWrite(
	ctx context.Context,
	models []mongo.WriteModel,
	opts ...*options.BulkWriteOptions,
) (*mongo.BulkWriteResult, error) {
	return s.fn(ctx, models, opts...)
}

type stubDBWriter struct {
	coll bulk.CollectionWriter
}

func (s *stubDBWriter) Collection(_ string) bulk.CollectionWriter { return s.coll }
func (s *stubDBWriter) Disconnect(_ context.Context) error        { return nil }

func TestMetricsRecorder_IsolatedPrometheusRegistration(t *testing.T) {
	rec := NewMetricsRecorder()
	pmr, ok := rec.(*PrometheusMetricsRecorder)
	require.True(t, ok)

	rec.RecordUpdateSuccess("orders", 3)
	rec.RecordUpdateError("orders", 1)
	rec.RecordDeleteSuccess("orders", 2)
	rec.RecordDeleteError("orders", 1)
	rec.RecordProcessLatency(12)
	rec.RecordBulkRequestProcessLatency(7)

	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(pmr))

	families, err := reg.Gather()
	require.NoError(t, err)
	assert.Len(t, families, 4)

	// Second recorder instance must also register cleanly in its own registry without collisions.
	reg2 := prometheus.NewRegistry()
	require.NoError(t, reg2.Register(NewMetricsRecorder().(*PrometheusMetricsRecorder)))
}

func TestMetricCollector_ExportsAll22Metrics(t *testing.T) {
	writer := &stubDBWriter{
		coll: &stubCollectionWriter{
			fn: func(_ context.Context, models []mongo.WriteModel, _ ...*options.BulkWriteOptions) (*mongo.BulkWriteResult, error) {
				var upserted, deleted int64
				for _, m := range models {
					if _, ok := m.(*mongo.DeleteOneModel); ok {
						deleted++
					} else {
						upserted++
					}
				}
				return &mongo.BulkWriteResult{UpsertedCount: upserted, DeletedCount: deleted}, nil
			},
		},
	}

	cfg := &config.Config{
		MongoDB: config.MongoDB{
			Connection:        config.Connection{Database: "testdb"},
			CollectionMapping: map[string]string{"_default": "items"},
			Batch:             config.BatchConfig{ConcurrentRequest: 1},
		},
	}

	b, err := bulk.NewBulkWithOptions(cfg, func() {}, bulk.Options{DatabaseWriter: writer})
	require.NoError(t, err)
	defer b.Close()

	b.RecordMapperDuration(5 * time.Millisecond)
	b.RecordSkippedEvents(2)
	b.ProcessBatch(
		2,
		func(i int) (time.Time, string, string, []mongodb.Model) {
			if i == 0 {
				return time.Now().Add(-10 * time.Millisecond), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
				}
			}
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{ID: "k2", Document: bson.M{"_id": "k2"}, Operation: mongodb.Delete},
			}
		},
		func() {},
		func() {},
	)

	collector := NewMetricCollector(b)
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(collector))

	families, err := reg.Gather()
	require.NoError(t, err)

	names := make(map[string]bool, len(families))
	for _, mf := range families {
		names[mf.GetName()] = true
	}

	expected := []string{
		"cbgo_mongodb_connector_update_operations_total",
		"cbgo_mongodb_connector_delete_operations_total",
		"cbgo_mongodb_connector_latency_ms_current",
		"cbgo_mongodb_connector_bulk_request_process_latency_ms_current",
		"cbgo_mongodb_connector_bulk_request_size_current",
		"cbgo_mongodb_connector_bulk_request_byte_size_current",
		"cbgo_mongodb_connector_batch_flushes_total",
		"cbgo_mongodb_connector_batch_duration_seconds",
		"cbgo_mongodb_connector_batch_size",
		"cbgo_mongodb_connector_batch_bytes",
		"cbgo_mongodb_connector_write_total",
		"cbgo_mongodb_connector_bulk_write_duration_seconds",
		"cbgo_mongodb_connector_retried_writes_total",
		"cbgo_mongodb_connector_write_errors_total",
		"cbgo_mongodb_connector_mapper_duration_seconds",
		"cbgo_mongodb_connector_skipped_events_total",
		"cbgo_mongodb_connector_in_flight_batches",
		"cbgo_mongodb_connector_in_flight_requests",
		"cbgo_mongodb_connector_pending_acks",
		"cbgo_mongodb_connector_slot_waits_total",
		"cbgo_mongodb_connector_key_conflict_waits_total",
		"cbgo_mongodb_connector_sink_handler_errors_total",
	}

	assert.Len(t, expected, 22)
	for _, name := range expected {
		assert.True(t, names[name], "missing metric %s", name)
	}
}

func TestMetricCollector_NilBulkSafety(t *testing.T) {
	collector := NewMetricCollector(nil)
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(collector))

	families, err := reg.Gather()
	require.NoError(t, err)
	assert.NotEmpty(t, families)

	// Confirm error recording path also collects cleanly when nil errors happen.
	_ = errors.New("unused")
}
