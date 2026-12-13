package dcpmongodb

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	godcp "github.com/Trendyol/go-dcp"
	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/couchbase"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	dcpCouchbase "github.com/Trendyol/go-dcp/couchbase"
	md "github.com/Trendyol/go-dcp/metadata"
	"github.com/Trendyol/go-dcp/models"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type fakeDcp struct {
	mu           sync.Mutex
	cfg          *dcpConfig.Dcp
	eventHandler models.EventHandler
	collectors   []prometheus.Collector
	meta         md.Metadata
	startFn      func()
	closeCalled  atomic.Int32
	commitCalled atomic.Int32
	readyCh      chan struct{}
}

func newFakeDcp(cfg *dcpConfig.Dcp) *fakeDcp {
	ch := make(chan struct{})
	close(ch)
	return &fakeDcp{cfg: cfg, readyCh: ch}
}

func (f *fakeDcp) WaitUntilReady() chan struct{} { return f.readyCh }
func (f *fakeDcp) Start() {
	if f.startFn != nil {
		f.startFn()
	}
}

func (f *fakeDcp) Close() {
	f.closeCalled.Add(1)
	f.mu.Lock()
	cols := append([]prometheus.Collector(nil), f.collectors...)
	f.mu.Unlock()
	for _, col := range cols {
		if closer, ok := col.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}
func (f *fakeDcp) Commit()                                         { f.commitCalled.Add(1) }
func (f *fakeDcp) GetConfig() *dcpConfig.Dcp                       { return f.cfg }
func (f *fakeDcp) GetClient() dcpCouchbase.Client                  { return nil }
func (f *fakeDcp) GetVersion() *dcpCouchbase.Version               { return nil }
func (f *fakeDcp) SetSystemEventHandler(models.SystemEventHandler) {}
func (f *fakeDcp) SetEventHandler(h models.EventHandler) {
	f.mu.Lock()
	f.eventHandler = h
	f.mu.Unlock()
}

func (f *fakeDcp) SetMetadata(m md.Metadata) {
	f.mu.Lock()
	f.meta = m
	f.mu.Unlock()
}

func (f *fakeDcp) SetMetricCollectors(c ...prometheus.Collector) {
	f.mu.Lock()
	f.collectors = append(f.collectors, c...)
	f.mu.Unlock()
}

type fakeDBWriter struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, models []mongo.WriteModel) (*mongo.BulkWriteResult, error)
}

type fakeCollWriter struct {
	db *fakeDBWriter
}

func (f *fakeDBWriter) Collection(_ string) bulk.CollectionWriter { return &fakeCollWriter{db: f} }
func (f *fakeDBWriter) Disconnect(_ context.Context) error        { return nil }

func (c *fakeCollWriter) BulkWrite(
	ctx context.Context,
	models []mongo.WriteModel,
	_ ...*options.BulkWriteOptions,
) (*mongo.BulkWriteResult, error) {
	c.db.mu.Lock()
	c.db.calls++
	fn := c.db.fn
	c.db.mu.Unlock()
	if fn != nil {
		return fn(ctx, models)
	}
	return &mongo.BulkWriteResult{UpsertedCount: int64(len(models))}, nil
}

type fakeMetadata struct {
	md.Metadata
}

func TestDefaultMapper(t *testing.T) {
	t.Run("mutation JSON", func(t *testing.T) {
		ev := couchbase.NewMutateEvent(
			[]byte("doc-1"),
			[]byte(`{"name":"alice","age":30,"big":9000000000,"price":19.5,"arr":[1,{"k":2}]}`),
			"_default",
			time.Now(),
			1,
			0,
		)
		models := DefaultMapper(ev)
		require.Len(t, models, 1)
		raw, ok := models[0].(*mongodb.Raw)
		require.True(t, ok)
		assert.Equal(t, mongodb.Upsert, raw.Operation)
		assert.Equal(t, "doc-1", raw.ID)
		assert.Equal(t, "doc-1", raw.Document["_id"])
		assert.Equal(t, "alice", raw.Document["name"])
		assert.Equal(t, int32(30), raw.Document["age"])
		assert.Equal(t, int64(9000000000), raw.Document["big"])
		assert.Equal(t, float64(19.5), raw.Document["price"])
	})

	t.Run("mutation Extended JSON preserves BSON types", func(t *testing.T) {
		ev := couchbase.NewMutateEvent(
			[]byte("doc-ext"),
			[]byte(`{"created":{"$date":"2026-01-01T00:00:00Z"},"count":7}`),
			"_default",
			time.Now(),
			1,
			0,
		)
		models := DefaultMapper(ev)
		require.Len(t, models, 1)
		raw := models[0].(*mongodb.Raw)
		assert.Equal(t, "doc-ext", raw.Document["_id"])
		assert.NotNil(t, raw.Document["created"])
	})

	t.Run("mutation trailing data and null literal handled safely", func(t *testing.T) {
		evTrailing := couchbase.NewMutateEvent([]byte("doc-t"), []byte(`{"a":1} extra`), "_default", time.Now(), 1, 0)
		models := DefaultMapper(evTrailing)
		require.Len(t, models, 1)
		assert.Equal(t, `{"a":1} extra`, models[0].(*mongodb.Raw).Document["value"])

		evNull := couchbase.NewMutateEvent([]byte("doc-n"), []byte(`null`), "_default", time.Now(), 1, 0)
		models = DefaultMapper(evNull)
		require.Len(t, models, 1)
		assert.Equal(t, "doc-n", models[0].(*mongodb.Raw).Document["_id"])
	})

	t.Run("parallel default batch mapper preserves exact item order", func(t *testing.T) {
		bm := newParallelDefaultBatchMapper(4)
		items := make([]models.BatchItem, 100)
		for i := range items {
			items[i] = models.BatchItem{
				Kind:           models.BatchEventMutation,
				Key:            []byte("k-" + string(rune('a'+(i%26)))),
				Value:          []byte(`{"n":1}`),
				CollectionName: "_default",
			}
		}
		mapped := bm(&models.Batch{Items: items})
		require.Len(t, mapped, 100)
		for i, m := range mapped {
			require.Len(t, m, 1)
			assert.Equal(t, string(items[i].Key), m[0].(*mongodb.Raw).ID)
		}
	})

	t.Run("mutation invalid JSON falls back to value field without panic", func(t *testing.T) {
		ev := couchbase.NewMutateEvent([]byte("doc-raw"), []byte("not-json-secret"), "_default", time.Now(), 1, 0)
		models := DefaultMapper(ev)
		require.Len(t, models, 1)
		raw := models[0].(*mongodb.Raw)
		assert.Equal(t, "doc-raw", raw.Document["_id"])
		assert.Equal(t, "not-json-secret", raw.Document["value"])
	})

	t.Run("delete and expire", func(t *testing.T) {
		del := couchbase.NewDeleteEvent([]byte("doc-del"), nil, "_default", time.Now(), 1, 0)
		models := DefaultMapper(del)
		require.Len(t, models, 1)
		raw := models[0].(*mongodb.Raw)
		assert.Equal(t, mongodb.Delete, raw.Operation)
		assert.Equal(t, bson.M{"_id": "doc-del"}, raw.Document)

		exp := couchbase.NewExpireEvent([]byte("doc-exp"), []byte(`{"tenant":"t1"}`), "_default", time.Now(), 1, 0)
		models = DefaultMapper(exp)
		require.Len(t, models, 1)
		raw = models[0].(*mongodb.Raw)
		assert.Equal(t, mongodb.Delete, raw.Operation)
		assert.Equal(t, "t1", raw.Document["tenant"])
		assert.Equal(t, "doc-exp", raw.Document["_id"])
	})

	t.Run("default flags produce Insert", func(t *testing.T) {
		ev := couchbase.Event{Key: []byte("doc-ins"), Value: []byte(`{"ok":true}`)}
		models := DefaultMapper(ev)
		require.Len(t, models, 1)
		assert.Equal(t, mongodb.Insert, models[0].(*mongodb.Raw).Operation)
	})
}

func TestBatchItemToEvent(t *testing.T) {
	now := time.Now()
	mut, ok := batchItemToEvent(&models.BatchItem{
		Kind: models.BatchEventMutation, Key: []byte("k"), Value: []byte(`{}`),
		ScopeName: "s", CollectionName: "c", EventTime: now, VbID: 3,
	})
	require.True(t, ok)
	assert.True(t, mut.IsMutated)
	assert.Equal(t, "s", mut.ScopeName)

	del, ok := batchItemToEvent(&models.BatchItem{Kind: models.BatchEventDeletion, Key: []byte("k")})
	require.True(t, ok)
	assert.True(t, del.IsDeleted)

	exp, ok := batchItemToEvent(&models.BatchItem{Kind: models.BatchEventExpiration, Key: []byte("k")})
	require.True(t, ok)
	assert.True(t, exp.IsExpired)

	_, ok = batchItemToEvent(&models.BatchItem{Kind: models.BatchEventKind(99)})
	assert.False(t, ok)
}

func TestConfigLoadingAndSafeYAMLEnvExpansion(t *testing.T) {
	t.Setenv("MONGO_TEST_PASS", "p:a\nss: injected")
	t.Setenv("MONGO_TEST_DB", "envdb")
	t.Setenv("MONGO_TEST_CONC", "8")

	yamlContent := `
bucketName: mybucket
mongodb:
  connection:
    uri: "mongodb://localhost:27017"
    database: ${MONGO_TEST_DB}
    username: admin
    password: "${MONGO_TEST_PASS}"
  collectionMapping:
    _default: items
  batch:
    concurrentRequest: ${MONGO_TEST_CONC}
    tickerDuration: ${UNSET_VAR_STAY}
`
	cfgPath := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(yamlContent), 0o600))

	// Replace tickerDuration with valid duration since ${UNSET_VAR_STAY} is not a duration.
	validYAML := `
bucketName: mybucket
mongodb:
  connection:
    uri: "mongodb://localhost:27017"
    database: ${MONGO_TEST_DB}
    username: admin
    password: "${MONGO_TEST_PASS}"
  collectionMapping:
    _default: items
  batch:
    concurrentRequest: ${MONGO_TEST_CONC}
    tickerDuration: 2s
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(validYAML), 0o600))

	cfg, err := newConfig(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, "envdb", cfg.MongoDB.Connection.Database)
	assert.Equal(t, "p:a\nss: injected", cfg.MongoDB.Connection.Password)
	assert.Equal(t, 8, cfg.MongoDB.Batch.ConcurrentRequest)

	// Missing file and invalid config types.
	_, err = newConfig(filepath.Join(t.TempDir(), "does-not-exist.yml"))
	require.Error(t, err)

	var nilCfg *config.Config
	_, err = newConfig(nilCfg)
	require.Error(t, err)

	_, err = newConfig(12345)
	require.Error(t, err)

	// Struct & pointer configs are cloned so caller isn't mutated.
	orig := config.Config{
		MongoDB: config.MongoDB{
			Connection:        config.Connection{URI: "localhost:27017", Database: "db"},
			CollectionMapping: map[string]string{"_default": "col"},
		},
	}
	cp, err := newConfig(orig)
	require.NoError(t, err)
	cp.MongoDB.CollectionMapping["_default"] = "changed"
	assert.Equal(t, "col", orig.MongoDB.CollectionMapping["_default"])

	cp2, err := newConfig(&orig)
	require.NoError(t, err)
	assert.Equal(t, "col", cp2.MongoDB.CollectionMapping["_default"])
}

func TestConnectorLifecycleAndBuilderOptions(t *testing.T) {
	baseCfg := func() config.Config {
		return config.Config{
			MongoDB: config.MongoDB{
				Connection:        config.Connection{URI: "localhost:27017", Database: "appdb"},
				CollectionMapping: map[string]string{"_default": "items"},
				Batch:             config.BatchConfig{ConcurrentRequest: 2},
			},
		}
	}

	t.Run("builder validations and partial build cleanup", func(t *testing.T) {
		_, err := NewConnectorBuilder(baseCfg()).SetMapper(nil).Build()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mapper cannot be nil")

		badMeta := baseCfg()
		badMeta.Dcp.Metadata.Type = "unknown_meta"
		_, err = NewConnectorBuilder(badMeta).Build()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported metadata type")

		fd := newFakeDcp(&dcpConfig.Dcp{})
		_, err = newConnector(baseCfg(), connectorOptions{
			mdFunc: func(_ dcpCouchbase.Client) md.Metadata { return nil },
			newDcpClientFn: func(*dcpConfig.Dcp, *config.Config, int, *connector, connectorOptions) (godcp.Dcp, error) {
				return fd, nil
			},
		})
		require.Error(t, err)
		assert.Equal(t, int32(1), fd.closeCalled.Load(), "dcp client must be closed when metadata func returns nil")

		_, err = newConnector(baseCfg(), connectorOptions{
			newDcpClientFn: func(*dcpConfig.Dcp, *config.Config, int, *connector, connectorOptions) (godcp.Dcp, error) {
				return nil, errors.New("dcp failed")
			},
		})
		require.Error(t, err)
	})

	t.Run("mapper, batchMapper, DcpEventHandler, Start, and Close", func(t *testing.T) {
		writer := &fakeDBWriter{}
		var fd *fakeDcp
		var createdConn *connector

		cfg := baseCfg()
		cfg.Dcp.Checkpoint.Type = "manual"
		customLogger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

		c, err := newConnector(cfg, connectorOptions{
			databaseWriter: writer,
			md:             fakeMetadata{},
			customLogger:   customLogger,
			loggerSet:      true,
			newDcpClientFn: func(dcpCfg *dcpConfig.Dcp, _ *config.Config, _ int, conn *connector, _ connectorOptions) (godcp.Dcp, error) {
				assert.Equal(t, dcpConfig.MetadataTypeNoop, dcpCfg.Metadata.Type)
				fd = newFakeDcp(dcpCfg)
				createdConn = conn
				return fd, nil
			},
		})
		require.NoError(t, err)
		require.NotNil(t, c.GetBulk())
		assert.Nil(t, c.GetDcpClient())
		assert.Nil(t, c.GetMongoClient())
		require.NotNil(t, fd.eventHandler)
		require.NotNil(t, fd.meta)
		require.Len(t, fd.collectors, 1)

		err = createdConn.handleBatch(&models.Batch{
			Items: []models.BatchItem{
				{Kind: models.BatchEventMutation, Key: []byte("k1"), Value: []byte(`{"a":1}`), CollectionName: "_default"},
				{Kind: models.BatchEventKind(99), Key: []byte("skip"), CollectionName: "_default"},
			},
		})
		require.NoError(t, err)

		// Exercise DcpEventHandler transitions.
		fd.eventHandler.BeforeRebalanceStart()
		fd.eventHandler.AfterRebalanceStart()
		fd.eventHandler.BeforeRebalanceEnd()
		fd.eventHandler.AfterRebalanceEnd()
		fd.eventHandler.BeforeStreamStop()
		fd.eventHandler.AfterStreamStop()
		fd.eventHandler.BeforeStreamStart()
		fd.eventHandler.AfterStreamStart()

		assert.Equal(t, int32(1), int32(writer.calls))
		assert.Equal(t, uint64(1), c.GetBulk().SnapshotMetrics().SkippedEventsTotal)

		c.Start()
		c.Close()
		c.Close() // idempotent
		assert.Equal(t, int32(1), fd.closeCalled.Load())
	})

	t.Run("BatchMapper handles extra trailing entries and empty items", func(t *testing.T) {
		writer := &fakeDBWriter{}
		var createdConn *connector

		c, err := newConnector(baseCfg(), connectorOptions{
			databaseWriter: writer,
			batchMapper: func(batch *models.Batch) [][]mongodb.Model {
				return [][]mongodb.Model{
					{&mongodb.Raw{ID: string(batch.Items[0].Key), Document: bson.M{"_id": string(batch.Items[0].Key)}, Operation: mongodb.Upsert}},
					nil,
					{&mongodb.Raw{ID: "extra", Document: bson.M{"_id": "extra"}, Operation: mongodb.Upsert}},
				}
			},
			newDcpClientFn: func(dcpCfg *dcpConfig.Dcp, _ *config.Config, _ int, conn *connector, _ connectorOptions) (godcp.Dcp, error) {
				createdConn = conn
				return newFakeDcp(dcpCfg), nil
			},
		})
		require.NoError(t, err)
		defer c.Close()

		require.NoError(t, createdConn.handleBatch(nil))
		require.NoError(t, createdConn.handleBatch(&models.Batch{
			Items: []models.BatchItem{
				{Kind: models.BatchEventMutation, Key: []byte("bm-1"), CollectionName: "_default"},
				{Kind: models.BatchEventMutation, Key: []byte("bm-2"), CollectionName: "_default"},
			},
		}))
		c.GetBulk().Drain()
		assert.Equal(t, 1, writer.calls)
		assert.Equal(t, uint64(1), c.GetBulk().SnapshotMetrics().SkippedEventsTotal)
	})

	t.Run("finite mode panics when shutdown drain times out", func(t *testing.T) {
		blockCh := make(chan struct{})
		writer := &fakeDBWriter{
			fn: func(ctx context.Context, _ []mongo.WriteModel) (*mongo.BulkWriteResult, error) {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-blockCh:
					return &mongo.BulkWriteResult{}, nil
				}
			},
		}

		cfg := baseCfg()
		cfg.Dcp.Dcp.Mode = dcpConfig.DcpModeFinite
		cfg.MongoDB.Batch.ConcurrentRequest = 2

		var fd *fakeDcp
		var createdConn *connector
		c, err := newConnector(cfg, connectorOptions{
			databaseWriter: writer,
			newDcpClientFn: func(dcpCfg *dcpConfig.Dcp, _ *config.Config, _ int, conn *connector, _ connectorOptions) (godcp.Dcp, error) {
				fd = newFakeDcp(dcpCfg)
				createdConn = conn
				return fd, nil
			},
		})
		require.NoError(t, err)
		createdConn.shutdownDrainTimeout = 30 * time.Millisecond

		fd.startFn = func() {
			_ = createdConn.handleBatch(&models.Batch{
				Items: []models.BatchItem{
					{Kind: models.BatchEventMutation, Key: []byte("stuck"), Value: []byte(`{"x":1}`), CollectionName: "_default"},
				},
			})
			// Simulate go-dcp closing collectors on finite shutdown while write is stuck.
			fd.Close()
		}

		assert.Panics(t, func() {
			c.Start()
		})
		close(blockCh)
	})
}

func TestBuilderChainingDoesNotMutateOtherBuilders(t *testing.T) {
	base := NewConnectorBuilder(config.Config{})
	reg := prometheus.NewRegistry()
	_ = reg
	customCol := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_custom_total"})

	b1 := base.SetMapper(DefaultMapper).
		SetSinkResponseHandler(nil).
		SetClient(nil).
		SetMetadata(fakeMetadata{}).
		SetLogger(slog.Default()).
		SetMetricCollectors(customCol)

	b2 := base.SetBatchMapper(func(_ *models.Batch) [][]mongodb.Model { return nil }).
		SetMetadataFunc(func(_ dcpCouchbase.Client) md.Metadata { return fakeMetadata{} })

	assert.NotNil(t, b1.mapper)
	assert.Nil(t, b1.batchMapper)
	assert.Nil(t, b2.mapper)
	assert.NotNil(t, b2.batchMapper)
	assert.Len(t, b1.metricCollectors, 1)
	assert.Empty(t, b2.metricCollectors)
}
