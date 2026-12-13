package bulk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type mockBulkCall struct {
	collection string
	models     []mongo.WriteModel
	ordered    bool
}

type mockDBWriter struct {
	mu              sync.Mutex
	calls           []mockBulkCall
	fn              func(ctx context.Context, collection string, models []mongo.WriteModel, ordered bool) (*mongo.BulkWriteResult, error)
	disconnectCalls atomic.Int32
	disconnectErr   error
}

type mockCollectionWriter struct {
	db         *mockDBWriter
	collection string
}

func (m *mockDBWriter) Collection(name string) CollectionWriter {
	return &mockCollectionWriter{db: m, collection: name}
}

func (m *mockDBWriter) Disconnect(_ context.Context) error {
	m.disconnectCalls.Add(1)
	return m.disconnectErr
}

func (m *mockDBWriter) recordedCalls() []mockBulkCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]mockBulkCall, len(m.calls))
	copy(out, m.calls)
	return out
}

func (c *mockCollectionWriter) BulkWrite(
	ctx context.Context,
	models []mongo.WriteModel,
	opts ...*options.BulkWriteOptions,
) (*mongo.BulkWriteResult, error) {
	ordered := false
	for _, o := range opts {
		if o != nil && o.Ordered != nil {
			ordered = *o.Ordered
		}
	}
	copied := make([]mongo.WriteModel, len(models))
	copy(copied, models)
	c.db.mu.Lock()
	c.db.calls = append(c.db.calls, mockBulkCall{
		collection: c.collection,
		models:     copied,
		ordered:    ordered,
	})
	c.db.mu.Unlock()

	if c.db.fn != nil {
		return c.db.fn(ctx, c.collection, copied, ordered)
	}
	var upserted, deleted int64
	for _, wm := range copied {
		if _, ok := wm.(*mongo.DeleteOneModel); ok {
			deleted++
		} else {
			upserted++
		}
	}
	return &mongo.BulkWriteResult{UpsertedCount: upserted, DeletedCount: deleted}, nil
}

type recordingSinkHandler struct {
	mu          sync.Mutex
	initCalled  bool
	closeCalled bool
	successes   []*SinkResponseContext
	errors      []*SinkResponseContext
	onErrorFn   func(*SinkResponseContext)
}

func (h *recordingSinkHandler) OnInit(_ *SinkResponseHandlerInitContext) {
	h.mu.Lock()
	h.initCalled = true
	h.mu.Unlock()
}

func (h *recordingSinkHandler) Close() {
	h.mu.Lock()
	h.closeCalled = true
	h.mu.Unlock()
}

func (h *recordingSinkHandler) OnSuccess(ctx *SinkResponseContext) {
	h.mu.Lock()
	h.successes = append(h.successes, ctx)
	h.mu.Unlock()
}

func (h *recordingSinkHandler) OnError(ctx *SinkResponseContext) {
	h.mu.Lock()
	h.errors = append(h.errors, ctx)
	fn := h.onErrorFn
	h.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

type recordingMetricsRecorder struct {
	mu             sync.Mutex
	updateSuccess  int64
	updateError    int64
	deleteSuccess  int64
	deleteError    int64
	processLatency int64
	bulkLatency    int64
}

func (r *recordingMetricsRecorder) RecordUpdateSuccess(_ string, count int64) {
	r.mu.Lock()
	r.updateSuccess += count
	r.mu.Unlock()
}

func (r *recordingMetricsRecorder) RecordUpdateError(_ string, count int64) {
	r.mu.Lock()
	r.updateError += count
	r.mu.Unlock()
}

func (r *recordingMetricsRecorder) RecordDeleteSuccess(_ string, count int64) {
	r.mu.Lock()
	r.deleteSuccess += count
	r.mu.Unlock()
}

func (r *recordingMetricsRecorder) RecordDeleteError(_ string, count int64) {
	r.mu.Lock()
	r.deleteError += count
	r.mu.Unlock()
}

func (r *recordingMetricsRecorder) RecordProcessLatency(latencyMs int64) {
	r.mu.Lock()
	r.processLatency = latencyMs
	r.mu.Unlock()
}

func (r *recordingMetricsRecorder) RecordBulkRequestProcessLatency(latencyMs int64) {
	r.mu.Lock()
	r.bulkLatency = latencyMs
	r.mu.Unlock()
}

func newTestConfig(concurrent int) *config.Config {
	cfg := &config.Config{
		MongoDB: config.MongoDB{
			Connection: config.Connection{
				URI:      "mongodb://localhost:27017",
				Database: "test_db",
			},
			CollectionMapping: map[string]string{
				"_default":    "testcollection",
				"shop.orders": "orders_coll",
				"orders":      "fallback_orders",
			},
			Batch: config.BatchConfig{
				TickerDuration:    time.Second,
				MessageCountLimit: 100,
				ByteSizeLimit:     "10mb",
				ConcurrentRequest: concurrent,
				MaxBulkWriteOps:   100,
			},
			RetryPolicy: config.RetryPolicy{
				MaxRetries:    2,
				MinRetryDelay: time.Millisecond,
				MaxRetryDelay: 5 * time.Millisecond,
			},
		},
	}
	cfg.ApplyDefaults()
	return cfg
}

func TestFilterAndNestedValue(t *testing.T) {
	b := &Bulk{
		shardKeys: []string{"customer.id", "tenant.profile.region", "scalar.deeper"},
	}

	doc := bson.M{
		"_id": "doc-1",
		"customer": bson.M{
			"id": "cust-123",
		},
		"tenant": map[string]any{
			"profile": bson.M{
				"region": "eu-west",
			},
		},
		"scalar": 42,
	}

	assert.Equal(t, "cust-123", b.getNestedValue(doc, "customer.id"))
	assert.Equal(t, "eu-west", b.getNestedValue(doc, "tenant.profile.region"))
	assert.Nil(t, b.getNestedValue(doc, "scalar.deeper"))
	assert.Nil(t, b.getNestedValue(doc, "missing.path"))
	assert.Nil(t, b.getNestedValue(nil, "customer.id"))
	assert.Nil(t, b.getNestedValue(doc, ""))

	filter := b.buildFilter(doc)
	assert.Equal(t, bson.M{
		"_id":                   "doc-1",
		"customer.id":           "cust-123",
		"tenant.profile.region": "eu-west",
	}, filter)
	assert.Nil(t, b.buildFilter(nil))
}

func TestResolveCollectionNamePrecedence(t *testing.T) {
	b := &Bulk{
		collectionMapping: map[string]string{
			"shop.orders": "scoped_orders",
			"orders":      "unscoped_orders",
			"_default":    "default_coll",
		},
		defaultCollection: "fallback_coll",
	}

	c, err := b.resolveCollectionName("shop", "orders", "explicit_coll")
	require.NoError(t, err)
	assert.Equal(t, "explicit_coll", c)

	c, err = b.resolveCollectionName("shop", "orders", "")
	require.NoError(t, err)
	assert.Equal(t, "scoped_orders", c)

	c, err = b.resolveCollectionName("other", "orders", "")
	require.NoError(t, err)
	assert.Equal(t, "unscoped_orders", c)

	c, err = b.resolveCollectionName("other", "unknown", "")
	require.NoError(t, err)
	assert.Equal(t, "fallback_coll", c)

	b.defaultCollection = ""
	_, err = b.resolveCollectionName("other", "unknown", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "there is no collection mapping")
}

func TestBuildWriteModelAndIdempotency(t *testing.T) {
	b := &Bulk{}

	t.Run("upsert/insert/update replaceOne are idempotent", func(t *testing.T) {
		for _, op := range []mongodb.OperationType{mongodb.Insert, mongodb.Update, mongodb.Upsert} {
			wm, opType, idem, isDel, err := b.buildWriteModel(&mongodb.ExecArgs{
				ID:        "k1",
				Document:  bson.M{"name": "a"},
				Operation: op,
			})
			require.NoError(t, err)
			assert.IsType(t, &mongo.ReplaceOneModel{}, wm)
			assert.Equal(t, op, opType)
			assert.True(t, idem)
			assert.False(t, isDel)
		}
	})

	t.Run("partial update uses UpdateOneModel and respects Idempotent flag", func(t *testing.T) {
		wm, opType, idem, isDel, err := b.buildWriteModel(&mongodb.ExecArgs{
			ID:        "k1",
			Update:    bson.M{"$inc": bson.M{"count": 1}},
			Operation: mongodb.Update,
		})
		require.NoError(t, err)
		uModel, ok := wm.(*mongo.UpdateOneModel)
		require.True(t, ok)
		assert.False(t, *uModel.Upsert)
		assert.Equal(t, mongodb.Update, opType)
		assert.False(t, idem)
		assert.False(t, isDel)

		wm, _, idem, _, err = b.buildWriteModel(&mongodb.ExecArgs{
			ID:         "k1",
			Update:     bson.M{"$set": bson.M{"status": "ok"}},
			Operation:  mongodb.Upsert,
			Idempotent: true,
		})
		require.NoError(t, err)
		uModel, ok = wm.(*mongo.UpdateOneModel)
		require.True(t, ok)
		assert.True(t, *uModel.Upsert)
		assert.True(t, idem)
	})

	t.Run("insert_only uses InsertOneModel and defaults non-idempotent", func(t *testing.T) {
		wm, opType, idem, isDel, err := b.buildWriteModel(&mongodb.ExecArgs{
			ID:        "k1",
			Document:  bson.M{"v": 1},
			Operation: mongodb.InsertOnly,
		})
		require.NoError(t, err)
		assert.IsType(t, &mongo.InsertOneModel{}, wm)
		assert.Equal(t, mongodb.InsertOnly, opType)
		assert.False(t, idem)
		assert.False(t, isDel)
	})

	t.Run("delete uses DeleteOneModel and is idempotent", func(t *testing.T) {
		wm, opType, idem, isDel, err := b.buildWriteModel(&mongodb.ExecArgs{
			ID:        "k1",
			Operation: mongodb.Delete,
		})
		require.NoError(t, err)
		assert.IsType(t, &mongo.DeleteOneModel{}, wm)
		assert.Equal(t, mongodb.Delete, opType)
		assert.True(t, idem)
		assert.True(t, isDel)
	})

	t.Run("custom WriteModel escape hatch", func(t *testing.T) {
		del := mongo.NewDeleteManyModel().SetFilter(bson.M{"old": true})
		wm, opType, idem, isDel, err := b.buildWriteModel(&mongodb.ExecArgs{WriteModel: del})
		require.NoError(t, err)
		assert.Equal(t, del, wm)
		assert.Equal(t, mongodb.Delete, opType)
		assert.True(t, idem)
		assert.True(t, isDel)

		ins := mongo.NewInsertOneModel().SetDocument(bson.M{"a": 1})
		_, opType, idem, isDel, err = b.buildWriteModel(&mongodb.ExecArgs{WriteModel: ins})
		require.NoError(t, err)
		assert.Equal(t, mongodb.InsertOnly, opType)
		assert.False(t, idem)
		assert.False(t, isDel)
	})

	t.Run("validation errors on missing filters or unknown op", func(t *testing.T) {
		_, _, _, _, err := b.buildWriteModel(&mongodb.ExecArgs{Operation: mongodb.Delete})
		require.Error(t, err)
		_, _, _, _, err = b.buildWriteModel(&mongodb.ExecArgs{Operation: mongodb.InsertOnly})
		require.Error(t, err)
		_, _, _, _, err = b.buildWriteModel(&mongodb.ExecArgs{Operation: mongodb.Upsert})
		require.Error(t, err)
		_, _, _, _, err = b.buildWriteModel(&mongodb.ExecArgs{Operation: mongodb.Update, Update: bson.M{"$set": bson.M{"a": 1}}})
		require.Error(t, err)
		_, _, _, _, err = b.buildWriteModel(&mongodb.ExecArgs{Operation: "bogus"})
		require.Error(t, err)
	})
}

func TestCoalesceAndWaveSplitting(t *testing.T) {
	b := &Bulk{}
	ops := []preparedOp{
		{collection: "c", orderingKey: "c\x00k1", args: &mongodb.ExecArgs{Operation: mongodb.Upsert}},
		{collection: "c", orderingKey: "c\x00k2", args: &mongodb.ExecArgs{Operation: mongodb.Upsert}},
		{collection: "c", orderingKey: "c\x00k1", args: &mongodb.ExecArgs{Operation: mongodb.Delete}},
	}
	coalesced := b.coalesceBatch(ops)
	require.Len(t, coalesced, 2)
	assert.Equal(t, "c\x00k2", coalesced[0].orderingKey)
	assert.Equal(t, "c\x00k1", coalesced[1].orderingKey)
	assert.Equal(t, mongodb.Delete, coalesced[1].args.Operation)

	// With SinkResponseHandler, coalescing is disabled and wave splitting separates duplicate keys.
	bWithHandler := &Bulk{sinkResponseHandler: &recordingSinkHandler{}}
	noCoalesce := bWithHandler.coalesceBatch(ops)
	require.Len(t, noCoalesce, 3)

	waves := splitIntoWaves(noCoalesce)
	require.Len(t, waves, 2)
	assert.Len(t, waves[0], 2)
	assert.Len(t, waves[1], 1)

	// Unkeyed items act as barriers in wave splitting.
	unkeyedOps := []preparedOp{
		{orderingKey: "c\x00k1"},
		{orderingKey: ""},
		{orderingKey: "c\x00k2"},
	}
	waves = splitIntoWaves(unkeyedOps)
	require.Len(t, waves, 3)
}

func TestSyncExecution_AckManualCommitAndMetrics(t *testing.T) {
	writer := &mockDBWriter{}
	rec := &recordingMetricsRecorder{}
	var commits atomic.Int32
	cfg := newTestConfig(1)
	cfg.Dcp.Checkpoint.Type = "manual"

	b, err := NewBulkWithOptions(cfg, func() { commits.Add(1) }, Options{
		DatabaseWriter:  writer,
		MetricsRecorder: rec,
	})
	require.NoError(t, err)

	var acked, batchCommits atomic.Int32
	b.ProcessBatch(
		2,
		func(i int) (time.Time, string, string, []mongodb.Model) {
			if i == 0 {
				return time.Now().Add(-5 * time.Millisecond), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "doc-1", Document: bson.M{"_id": "doc-1", "v": 1}, Operation: mongodb.Upsert},
				}
			}
			return time.Now(), "shop", "orders", []mongodb.Model{
				&mongodb.Raw{ID: "ord-1", Document: bson.M{"_id": "ord-1"}, Operation: mongodb.Delete},
			}
		},
		func() { acked.Add(1) },
		func() { batchCommits.Add(1) },
	)

	assert.Equal(t, int32(1), acked.Load())
	assert.Equal(t, int32(1), batchCommits.Load())
	assert.Equal(t, int32(0), commits.Load())
	assert.Len(t, writer.recordedCalls(), 2)

	snap := b.SnapshotMetrics()
	assert.Equal(t, uint64(1), snap.BatchFlushesSuccess)
	assert.Equal(t, int64(2), snap.BulkRequestSize)
	assert.Equal(t, uint64(1), snap.UpdateOpsByCollectionStatus[LegacyOpMetricKey{Collection: "testcollection", Status: "success"}])
	assert.Equal(t, uint64(1), snap.DeleteOpsByCollectionStatus[LegacyOpMetricKey{Collection: "orders_coll", Status: "success"}])
	assert.Equal(t, int64(1), rec.updateSuccess)
	assert.Equal(t, int64(1), rec.deleteSuccess)

	b.Close()
	assert.Equal(t, int32(1), writer.disconnectCalls.Load())
}

func TestSyncExecution_PreCanceledContextNeverAcks(t *testing.T) {
	writer := &mockDBWriter{}
	cfg := newTestConfig(1)
	b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
	require.NoError(t, err)
	defer b.Close()

	// Case 1: canceled before ProcessBatch is called.
	b.Cancel()
	var acked atomic.Int32
	b.ProcessBatch(
		1,
		func(_ int) (time.Time, string, string, []mongodb.Model) {
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
			}
		},
		func() { acked.Add(1) },
		nil,
	)
	assert.Equal(t, int32(0), acked.Load())
	assert.Empty(t, writer.recordedCalls())

	// Case 2: canceled during mapping of an empty batch — must NEVER ack.
	b2, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
	require.NoError(t, err)
	defer b2.Close()

	var emptyAcked atomic.Int32
	b2.ProcessBatch(
		1,
		func(_ int) (time.Time, string, string, []mongodb.Model) {
			b2.Cancel()
			return time.Now(), "_default", "_default", nil
		},
		func() { emptyAcked.Add(1) },
		nil,
	)
	assert.Equal(t, int32(0), emptyAcked.Load())
}

func TestBulkWriteException_NeverSilentlySwallowedWithoutHandler(t *testing.T) {
	writer := &mockDBWriter{
		fn: func(_ context.Context, _ string, _ []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
			return &mongo.BulkWriteResult{}, mongo.BulkWriteException{
				WriteErrors: []mongo.BulkWriteError{
					{WriteError: mongo.WriteError{Index: 0, Code: 121, Message: "document failed validation"}},
				},
			}
		},
	}

	cfg := newTestConfig(1)
	b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
	require.NoError(t, err)
	defer b.Close()

	var acked atomic.Int32
	assert.Panics(t, func() {
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "bad", Document: bson.M{"_id": "bad"}, Operation: mongodb.Upsert},
				}
			},
			func() { acked.Add(1) },
			nil,
		)
	})
	assert.Equal(t, int32(0), acked.Load(), "failed batch must never be acked")
	snap := b.SnapshotMetrics()
	assert.Equal(t, uint64(1), snap.BatchFlushesError)
	assert.Equal(t, uint64(1), snap.WriteErrorsByClass[errClassValidation])
}

func TestBulkWriteException_WithSinkResponseHandlerIsolatesAndRetriesPartial(t *testing.T) {
	var attempt atomic.Int32
	writer := &mockDBWriter{
		fn: func(_ context.Context, _ string, models []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
			cur := attempt.Add(1)
			if cur == 1 {
				// 3 ops: index 0 succeeds, index 1 hits non-retryable E11000, index 2 hits retryable NotWritablePrimary (10107).
				return &mongo.BulkWriteResult{UpsertedCount: 1}, mongo.BulkWriteException{
					WriteErrors: []mongo.BulkWriteError{
						{WriteError: mongo.WriteError{Index: 1, Code: 11000, Message: "duplicate key"}},
						{WriteError: mongo.WriteError{Index: 2, Code: 10107, Message: "not writable primary"}},
					},
				}
			}
			// Retry attempt should receive ONLY index 2 (len == 1).
			assert.Len(t, models, 1)
			return &mongo.BulkWriteResult{UpsertedCount: int64(len(models))}, nil
		},
	}

	handler := &recordingSinkHandler{}
	cfg := newTestConfig(1)
	b, err := NewBulkWithOptions(cfg, nil, Options{
		DatabaseWriter:      writer,
		SinkResponseHandler: handler,
	})
	require.NoError(t, err)
	assert.True(t, handler.initCalled)

	var acked atomic.Int32
	b.ProcessBatch(
		3,
		func(i int) (time.Time, string, string, []mongodb.Model) {
			id := fmt.Sprintf("k-%d", i)
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{ID: id, Document: bson.M{"_id": id}, Operation: mongodb.Upsert},
			}
		},
		func() { acked.Add(1) },
		nil,
	)

	assert.Equal(t, int32(1), acked.Load())
	assert.Equal(t, int32(2), attempt.Load())
	assert.Len(t, handler.successes, 2)
	assert.Len(t, handler.errors, 1)
	assert.Contains(t, handler.errors[0].Err.Error(), "code 11000")

	snap := b.SnapshotMetrics()
	assert.Equal(t, uint64(1), snap.RetriedWritesTotal)
	assert.Equal(t, uint64(1), snap.SinkHandlerErrorsTotal)
	assert.Equal(t, uint64(1), snap.WriteErrorsByClass[errClassDuplicateKey])
	assert.Equal(t, uint64(1), snap.WriteErrorsByClass[errClassPrimaryChange])

	b.Close()
	assert.True(t, handler.closeCalled)
}

func TestBulkWriteException_OrderedAndWriteConcernError(t *testing.T) {
	t.Run("ordered mode retries failed retryable op plus trailing unexecuted ops", func(t *testing.T) {
		var attempt atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, models []mongo.WriteModel, ordered bool) (*mongo.BulkWriteResult, error) {
				assert.True(t, ordered)
				if attempt.Add(1) == 1 {
					return &mongo.BulkWriteResult{UpsertedCount: 1}, mongo.BulkWriteException{
						WriteErrors: []mongo.BulkWriteError{
							{WriteError: mongo.WriteError{Index: 1, Code: 10107, Message: "stepped down"}},
						},
					}
				}
				assert.Len(t, models, 2, "must retry index 1 and unexecuted index 2")
				return &mongo.BulkWriteResult{UpsertedCount: 2}, nil
			},
		}

		ordered := true
		cfg := newTestConfig(1)
		cfg.MongoDB.Ordered = &ordered
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		var acked atomic.Int32
		b.ProcessBatch(
			3,
			func(i int) (time.Time, string, string, []mongodb.Model) {
				id := fmt.Sprintf("ord-%d", i)
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: id, Document: bson.M{"_id": id}, Operation: mongodb.Upsert},
				}
			},
			func() { acked.Add(1) },
			nil,
		)
		assert.Equal(t, int32(1), acked.Load())
		assert.Equal(t, int32(2), attempt.Load())
	})

	t.Run("write concern error retries for idempotent batch", func(t *testing.T) {
		var attempt atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, models []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				if attempt.Add(1) == 1 {
					return &mongo.BulkWriteResult{}, mongo.BulkWriteException{
						WriteConcernError: &mongo.WriteConcernError{Code: 64, Message: "waiting for replication timed out"},
					}
				}
				return &mongo.BulkWriteResult{UpsertedCount: int64(len(models))}, nil
			},
		}

		cfg := newTestConfig(1)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		var acked atomic.Int32
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
				}
			},
			func() { acked.Add(1) },
			nil,
		)
		assert.Equal(t, int32(1), acked.Load())
		assert.Equal(t, int32(2), attempt.Load())
	})
}

func TestIdempotencyGatedRetries(t *testing.T) {
	t.Run("non-idempotent InsertOnly is NOT retried on io.EOF", func(t *testing.T) {
		var calls atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, _ []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				calls.Add(1)
				return nil, io.EOF
			},
		}
		cfg := newTestConfig(1)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		assert.Panics(t, func() {
			b.ProcessBatch(
				1,
				func(_ int) (time.Time, string, string, []mongodb.Model) {
					return time.Now(), "_default", "_default", []mongodb.Model{
						&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.InsertOnly},
					}
				},
				func() {},
				nil,
			)
		})
		assert.Equal(t, int32(1), calls.Load(), "non-idempotent write must not retry ambiguous io.EOF")
	})

	t.Run("non-idempotent InsertOnly IS retried on unambiguous NotWritablePrimary", func(t *testing.T) {
		var calls atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, _ []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				if calls.Add(1) == 1 {
					return nil, mongo.CommandError{Code: 10107, Message: "not writable primary"}
				}
				return &mongo.BulkWriteResult{InsertedCount: 1}, nil
			},
		}
		cfg := newTestConfig(1)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		var acked atomic.Int32
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.InsertOnly},
				}
			},
			func() { acked.Add(1) },
			nil,
		)
		assert.Equal(t, int32(1), acked.Load())
		assert.Equal(t, int32(2), calls.Load())
	})

	t.Run("idempotent Upsert IS retried on io.EOF and timeout", func(t *testing.T) {
		var calls atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, _ []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				switch calls.Add(1) {
				case 1:
					return nil, io.EOF
				case 2:
					return nil, context.DeadlineExceeded
				default:
					return &mongo.BulkWriteResult{UpsertedCount: 1}, nil
				}
			},
		}
		cfg := newTestConfig(1)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		var acked atomic.Int32
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
				}
			},
			func() { acked.Add(1) },
			nil,
		)
		assert.Equal(t, int32(1), acked.Load())
		assert.Equal(t, int32(3), calls.Load())
	})
}

func TestAsyncPipeline_OrderingFIFOAndBackpressure(t *testing.T) {
	t.Run("cross-batch hot-key conflict ordering and FIFO ack order", func(t *testing.T) {
		batch1Started := make(chan struct{})
		releaseBatch1 := make(chan struct{})

		var (
			mu       sync.Mutex
			execSeq  []string
			ackOrder []int
		)

		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, models []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				rm := models[0].(*mongo.ReplaceOneModel)
				doc := rm.Replacement.(bson.M)
				tag := doc["tag"].(string)
				if tag == "b1" {
					close(batch1Started)
					<-releaseBatch1
				}
				mu.Lock()
				execSeq = append(execSeq, tag)
				mu.Unlock()
				return &mongo.BulkWriteResult{UpsertedCount: 1}, nil
			},
		}

		cfg := newTestConfig(4)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		// Batch 1: key "hot" (blocks)
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "hot", Document: bson.M{"_id": "hot", "tag": "b1"}, Operation: mongodb.Upsert},
				}
			},
			func() { mu.Lock(); ackOrder = append(ackOrder, 1); mu.Unlock() },
			nil,
		)
		<-batch1Started

		// Batch 2: distinct key "cold" (finishes immediately while batch 1 is still running, but MUST NOT ack before batch 1!)
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "cold", Document: bson.M{"_id": "cold", "tag": "b2"}, Operation: mongodb.Upsert},
				}
			},
			func() { mu.Lock(); ackOrder = append(ackOrder, 2); mu.Unlock() },
			nil,
		)

		// Wait until b2 executes before releasing b1.
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(execSeq) == 1 && execSeq[0] == "b2"
		}, 2*time.Second, 5*time.Millisecond)

		mu.Lock()
		assert.Empty(t, ackOrder, "batch 2 must wait for batch 1 before acking")
		mu.Unlock()

		// Batch 3: same key "hot" — submit must block on key conflict until batch 1 completes.
		b3Submitted := make(chan struct{})
		go func() {
			b.ProcessBatch(
				1,
				func(_ int) (time.Time, string, string, []mongodb.Model) {
					return time.Now(), "_default", "_default", []mongodb.Model{
						&mongodb.Raw{ID: "hot", Document: bson.M{"_id": "hot", "tag": "b3"}, Operation: mongodb.Upsert},
					}
				},
				func() { mu.Lock(); ackOrder = append(ackOrder, 3); mu.Unlock() },
				nil,
			)
			close(b3Submitted)
		}()

		require.Eventually(t, func() bool {
			return b.SnapshotMetrics().KeyConflictWaitsTotal >= 1
		}, 2*time.Second, 5*time.Millisecond)

		close(releaseBatch1)
		<-b3Submitted
		b.Drain()

		assert.Equal(t, []string{"b2", "b1", "b3"}, execSeq)
		assert.Equal(t, []int{1, 2, 3}, ackOrder)
	})

	t.Run("bounded pendingAcks enforces backpressure on submit and submitEmpty", func(t *testing.T) {
		headStarted := make(chan struct{})
		releaseHead := make(chan struct{})

		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, models []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				rm := models[0].(*mongo.ReplaceOneModel)
				if rm.Replacement.(bson.M)["_id"] == "head" {
					close(headStarted)
					<-releaseHead
				}
				return &mongo.BulkWriteResult{UpsertedCount: 1}, nil
			},
		}

		// concurrentRequest=2 => maxPendingAcks=4.
		cfg := newTestConfig(2)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		// Submit head (pendingAcks=1, blocks).
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "head", Document: bson.M{"_id": "head"}, Operation: mongodb.Upsert},
				}
			},
			func() {},
			nil,
		)
		<-headStarted

		// Fill pendingAcks to maxPendingAcks (4) with fast distinct batches (done=true, stuck behind head).
		for i := range 3 {
			id := fmt.Sprintf("fill-%d", i)
			b.ProcessBatch(
				1,
				func(_ int) (time.Time, string, string, []mongodb.Model) {
					return time.Now(), "_default", "_default", []mongodb.Model{
						&mongodb.Raw{ID: id, Document: bson.M{"_id": id}, Operation: mongodb.Upsert},
					}
				},
				func() {},
				nil,
			)
		}

		require.Eventually(t, func() bool {
			return b.SnapshotMetrics().PendingAcks == 4
		}, 2*time.Second, 5*time.Millisecond)

		// Next empty batch must block on pendingAcks backpressure until head finishes!
		emptyDone := make(chan struct{})
		go func() {
			b.ProcessBatch(
				1,
				func(_ int) (time.Time, string, string, []mongodb.Model) {
					return time.Now(), "_default", "_default", nil
				},
				func() {},
				nil,
			)
			close(emptyDone)
		}()

		require.Eventually(t, func() bool {
			return b.SnapshotMetrics().SlotWaitsTotal >= 1
		}, 2*time.Second, 5*time.Millisecond)

		select {
		case <-emptyDone:
			t.Fatal("submitEmpty should block while pendingAcks is at capacity")
		case <-time.After(30 * time.Millisecond):
		}

		close(releaseHead)
		select {
		case <-emptyDone:
		case <-time.After(2 * time.Second):
			t.Fatal("submitEmpty did not unblock after head-of-line batch finished")
		}
		b.Drain()
		assert.Equal(t, int64(0), b.SnapshotMetrics().PendingAcks)
	})
}

func TestRetryHelpersAndErrorClassification(t *testing.T) {
	assert.Equal(t, "", classifyMongoError(nil))
	assert.Equal(t, errClassTimeout, classifyMongoError(context.DeadlineExceeded))
	assert.Equal(t, errClassNetwork, classifyMongoError(io.EOF))
	assert.Equal(t, errClassNetwork, classifyMongoError(io.ErrUnexpectedEOF))
	assert.Equal(t, errClassPrimaryChange, classifyMongoError(mongo.CommandError{Code: 10107}))
	assert.Equal(t, errClassDuplicateKey, classifyMongoError(mongo.CommandError{Code: 11000}))
	assert.Equal(t, errClassValidation, classifyMongoError(mongo.CommandError{Code: 121}))
	assert.Equal(t, errClassAuth, classifyMongoError(mongo.CommandError{Code: 18}))
	assert.Equal(t, errClassWriteConcern, classifyMongoError(mongo.BulkWriteException{
		WriteConcernError: &mongo.WriteConcernError{Code: 64},
	}))
	assert.Equal(t, errClassAuth, classifyMongoError(errors.New("unauthorized access")))
	assert.Equal(t, errClassValidation, classifyMongoError(errors.New("schema validation failed")))
	assert.Equal(t, errClassDuplicateKey, classifyMongoError(errors.New("E11000 duplicate key")))
	assert.Equal(t, errClassWriteConcern, classifyMongoError(errors.New("write concern failed")))
	assert.Equal(t, errClassOther, classifyMongoError(errors.New("mystery error")))

	timeoutErr := &net.DNSError{IsTimeout: true}
	assert.Equal(t, errClassTimeout, classifyMongoError(timeoutErr))
	assert.True(t, isRetryableMongoError(timeoutErr, true))
	assert.False(t, isRetryableMongoError(timeoutErr, false))
	assert.False(t, isRetryableMongoError(context.Canceled, true))
	assert.False(t, isRetryableMongoError(mongo.ErrClientDisconnected, true))
	assert.True(t, isRetryableMongoError(mongo.CommandError{Code: 999, Labels: []string{"RetryableWriteError"}}, false))

	// Jittered backoff stays within ±20% of base.
	base := 100 * time.Millisecond
	for range 20 {
		d := jitteredBackoff(base)
		assert.GreaterOrEqual(t, d, 80*time.Millisecond)
		assert.LessOrEqual(t, d, 120*time.Millisecond)
	}
	assert.Equal(t, time.Millisecond, jitteredBackoff(time.Millisecond))

	// sleepWithContext handles immediate, normal, and canceled contexts.
	assert.True(t, sleepWithContext(context.Background(), 0))
	assert.True(t, sleepWithContext(context.Background(), time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, sleepWithContext(ctx, time.Second))
}

func TestMultiChunkExecutionAndEstimateSize(t *testing.T) {
	writer := &mockDBWriter{}
	cfg := newTestConfig(2)
	cfg.MongoDB.Batch.MaxBulkWriteOps = 2

	b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
	require.NoError(t, err)
	defer b.Close()

	// 5 items across 1 collection with maxBulkWriteOps=2 => 3 BulkWrite chunks in one wave.
	var acked atomic.Int32
	b.ProcessBatch(
		5,
		func(i int) (time.Time, string, string, []mongodb.Model) {
			id := fmt.Sprintf("item-%d", i)
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{
					ID: id,
					Document: bson.M{
						"_id":  id,
						"tags": bson.A{"a", "b"},
						"raw":  []byte("payload"),
						"meta": map[string]any{"nested": []any{1, "x"}},
					},
					Operation: mongodb.Upsert,
				},
			}
		},
		func() { acked.Add(1) },
		nil,
	)
	b.Drain()
	assert.Equal(t, int32(1), acked.Load())
	assert.Len(t, writer.recordedCalls(), 3)
}

func TestAsyncPipeline_FatalErrorAndBarrierAndCloseEdges(t *testing.T) {
	t.Run("async fatal error stops FIFO acks and propagates on Drain", func(t *testing.T) {
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, _ []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				return nil, mongo.CommandError{Code: 13, Message: "unauthorized"}
			},
		}
		cfg := newTestConfig(2)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		var acked atomic.Int32
		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
				}
			},
			func() { acked.Add(1) },
			nil,
		)

		assert.Panics(t, func() {
			b.Drain()
		})
		assert.Equal(t, int32(0), acked.Load())
	})

	t.Run("unkeyed barrier waits for in-flight batches and blocks subsequent batches", func(t *testing.T) {
		writer := &mockDBWriter{}
		cfg := newTestConfig(4)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer})
		require.NoError(t, err)
		defer b.Close()

		b.ProcessBatch(
			1,
			func(_ int) (time.Time, string, string, []mongodb.Model) {
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{WriteModel: mongo.NewDeleteManyModel().SetFilter(bson.M{"stale": true})},
				}
			},
			func() {},
			nil,
		)
		b.Drain()
		assert.Len(t, writer.recordedCalls(), 1)
	})

	t.Run("rebalance pause skips ProcessBatch and Close logs disconnect error", func(t *testing.T) {
		writer := &mockDBWriter{disconnectErr: errors.New("disconnect failed")}
		var commits atomic.Int32
		cfg := newTestConfig(2)
		cfg.Dcp.Checkpoint.Type = "manual"
		b, err := NewBulkWithOptions(cfg, func() { commits.Add(1) }, Options{DatabaseWriter: writer})
		require.NoError(t, err)

		b.PrepareStartRebalancing()
		b.ProcessBatch(1, func(_ int) (time.Time, string, string, []mongodb.Model) {
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{ID: "ignored", Document: bson.M{"_id": "ignored"}, Operation: mongodb.Upsert},
			}
		}, func() {}, nil)
		assert.Empty(t, writer.recordedCalls())

		b.PrepareEndRebalancing()
		b.ProcessBatch(1, func(_ int) (time.Time, string, string, []mongodb.Model) {
			return time.Now(), "_default", "_default", []mongodb.Model{
				&mongodb.Raw{ID: "k1", Document: bson.M{"_id": "k1"}, Operation: mongodb.Upsert},
			}
		}, func() {}, nil)
		b.Drain()
		b.onBatchAcked(nil)
		assert.GreaterOrEqual(t, commits.Load(), int32(1))

		b.Cancel()
		b.Close()
		assert.Equal(t, int32(1), writer.disconnectCalls.Load())
	})

	t.Run("BulkWriteException with combined WriteErrors and WriteConcernError", func(t *testing.T) {
		var attempt atomic.Int32
		writer := &mockDBWriter{
			fn: func(_ context.Context, _ string, models []mongo.WriteModel, _ bool) (*mongo.BulkWriteResult, error) {
				if attempt.Add(1) == 1 {
					return &mongo.BulkWriteResult{UpsertedCount: 1}, mongo.BulkWriteException{
						WriteErrors: []mongo.BulkWriteError{
							{WriteError: mongo.WriteError{Index: 1, Code: 11000, Message: "dup"}},
						},
						WriteConcernError: &mongo.WriteConcernError{Code: 64, Message: "wtimeout"},
					}
				}
				return &mongo.BulkWriteResult{UpsertedCount: int64(len(models))}, nil
			},
		}
		handler := &recordingSinkHandler{}
		cfg := newTestConfig(1)
		b, err := NewBulkWithOptions(cfg, nil, Options{DatabaseWriter: writer, SinkResponseHandler: handler})
		require.NoError(t, err)
		defer b.Close()

		b.ProcessBatch(
			2,
			func(i int) (time.Time, string, string, []mongodb.Model) {
				id := fmt.Sprintf("k-%d", i)
				return time.Now(), "_default", "_default", []mongodb.Model{
					&mongodb.Raw{ID: id, Document: bson.M{"_id": id}, Operation: mongodb.Upsert},
				}
			},
			func() {},
			nil,
		)
		assert.Equal(t, int32(2), attempt.Load())
		assert.Len(t, handler.errors, 1)
		assert.Len(t, handler.successes, 1)
	})

	t.Run("mongoDatabaseWriter ownsClient false does not disconnect", func(t *testing.T) {
		assert.Nil(t, newMongoDatabaseWriter(nil, "db", true))
		w := &mongoDatabaseWriter{ownsClient: false}
		assert.NoError(t, w.Disconnect(context.Background()))
	})

	t.Run("metrics cardinality cap overflows to __other__", func(t *testing.T) {
		m := newBulkMetrics()
		for i := range maxWriteMetricKeys + 5 {
			c := fmt.Sprintf("coll_%d", i)
			m.recordWriteOps(c, "upsert", statusSuccess, 1)
			m.recordLegacyUpdate(c, statusSuccess, 1)
		}
		writes, updates, _ := m.snapshotMaps()
		assert.Greater(t, writes[WriteMetricKey{Collection: otherMetricLabel, Operation: otherMetricLabel, Status: statusSuccess}], uint64(0))
		assert.Greater(t, updates[LegacyOpMetricKey{Collection: otherMetricLabel, Status: statusSuccess}], uint64(0))
	})
}
