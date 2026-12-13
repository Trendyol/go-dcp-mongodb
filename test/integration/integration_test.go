package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dcpmongodb "github.com/Trendyol/go-dcp-mongodb"
	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/couchbase"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	"github.com/Trendyol/go-dcp/models"
	"github.com/couchbase/gocb/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	defaultCBHost        = "localhost:8091"
	defaultCBUser        = "user"
	defaultCBPass        = "password"
	defaultMongoURI      = "mongodb://localhost:27017"
	travelSampleDocCount = 31591
)

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func cbHost() string   { return envOr("CB_HOST", defaultCBHost) }
func cbUser() string   { return envOr("CB_USERNAME", defaultCBUser) }
func cbPass() string   { return envOr("CB_PASSWORD", defaultCBPass) }
func mongoURI() string { return envOr("MONGO_URI", defaultMongoURI) }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func newMongoClient(t *testing.T) *mongo.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := mongo.Connect(ctx, options.Client().ApplyURI(mongoURI()))
	require.NoError(t, err)
	require.NoError(t, c.Ping(ctx, nil))
	t.Cleanup(func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dCancel()
		_ = c.Disconnect(dCtx)
	})
	return c
}

func newCouchbaseCluster(t *testing.T) *gocb.Cluster {
	t.Helper()
	host := strings.TrimPrefix(strings.TrimPrefix(cbHost(), "http://"), "https://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	cluster, err := gocb.Connect("couchbase://"+host, gocb.ClusterOptions{
		Authenticator: gocb.PasswordAuthenticator{
			Username: cbUser(),
			Password: cbPass(),
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cluster.Close(nil) })
	return cluster
}

func flushBucket(t *testing.T, bucket string) {
	t.Helper()
	url := fmt.Sprintf("http://%s/pools/default/buckets/%s/controller/doFlush",
		strings.TrimPrefix(strings.TrimPrefix(cbHost(), "http://"), "https://"), bucket)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, nil)
	require.NoError(t, err)
	req.SetBasicAuth(cbUser(), cbPass())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	time.Sleep(1500 * time.Millisecond)
}

func baseConnectorConfig(t *testing.T, bucket, dbName, mongoColl string, groupName string) config.Config {
	t.Helper()
	return config.Config{
		Dcp: dcpConfig.Dcp{
			Hosts:      []string{cbHost()},
			Username:   cbUser(),
			Password:   cbPass(),
			BucketName: bucket,
			RollbackMitigation: dcpConfig.RollbackMitigation{
				Disabled: true,
			},
			API: dcpConfig.API{
				Disabled: true,
			},
			Metric: dcpConfig.Metric{
				Path: "/metrics",
			},
			Dcp: dcpConfig.ExternalDcp{
				Group: dcpConfig.DCPGroup{
					Name: groupName,
					Membership: dcpConfig.DCPGroupMembership{
						Type: "static",
					},
				},
			},
			Metadata: dcpConfig.Metadata{
				Type: dcpConfig.MetadataTypeNoop,
			},
		},
		MongoDB: config.MongoDB{
			Connection: config.Connection{
				URI:      mongoURI(),
				Database: dbName,
			},
			CollectionMapping: map[string]string{
				"_default": mongoColl,
			},
			Batch: config.BatchConfig{
				TickerDuration:    200 * time.Millisecond,
				MessageCountLimit: 1000,
				ByteSizeLimit:     "10mb",
				ConcurrentRequest: 4,
			},
		},
	}
}

func startConnectorAsync(t *testing.T, conn dcpmongodb.Connector) func() {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.Start()
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			conn.Close()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Errorf("connector Start did not exit within 20s after Close")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func TestTravelSampleBackfillAndMetrics(t *testing.T) {
	mc := newMongoClient(t)
	dbName := fmt.Sprintf("e2e_backfill_%d", time.Now().UnixNano())
	collName := "travel"
	coll := mc.Database(dbName).Collection(collName)
	t.Cleanup(func() {
		_ = mc.Database(dbName).Drop(context.Background())
	})

	port := freePort(t)
	cfg := baseConnectorConfig(t, "dcp-test", dbName, collName, "grp-backfill")
	cfg.Dcp.API.Disabled = false
	cfg.Dcp.API.Port = port

	conn, err := dcpmongodb.NewConnectorBuilder(cfg).Build()
	require.NoError(t, err)
	stop := startConnectorAsync(t, conn)

	require.Eventually(t, func() bool {
		n, err := coll.CountDocuments(context.Background(), bson.M{})
		return err == nil && n == travelSampleDocCount
	}, 2*time.Minute, 250*time.Millisecond, "expected all 31,591 travel-sample documents in MongoDB")

	// Verify sample document integrity.
	var sample bson.M
	require.NoError(t, coll.FindOne(context.Background(), bson.M{"_id": "airline_10"}).Decode(&sample))
	assert.Equal(t, "airline_10", sample["_id"])
	assert.Equal(t, "airline", sample["type"])

	// Verify Prometheus metrics endpoint exposes legacy + extended MongoDB sink metrics.
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	require.NoError(t, err)
	bodyBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body := string(bodyBytes)

	for _, metricName := range []string{
		"cbgo_mongodb_connector_update_operations_total",
		"cbgo_mongodb_connector_latency_ms_current",
		"cbgo_mongodb_connector_bulk_request_process_latency_ms_current",
		"cbgo_mongodb_connector_batch_flushes_total",
		"cbgo_mongodb_connector_write_total",
		"cbgo_mongodb_connector_batch_duration_seconds",
	} {
		assert.Contains(t, body, metricName)
	}

	stop()
}

func TestLiveOperationsHotKeyMultiCollectionPartialUpdateAndBatchMapper(t *testing.T) {
	flushBucket(t, "live-test")
	mc := newMongoClient(t)
	cluster := newCouchbaseCluster(t)
	bucket := cluster.Bucket("live-test")
	require.NoError(t, bucket.WaitUntilReady(15*time.Second, nil))

	defaultCBColl := bucket.DefaultCollection()
	ordersCBColl := bucket.Scope("shop").Collection("orders")

	dbName := fmt.Sprintf("e2e_live_%d", time.Now().UnixNano())
	defaultMongoColl := mc.Database(dbName).Collection("default_docs")
	ordersMongoColl := mc.Database(dbName).Collection("shop_orders")
	t.Cleanup(func() {
		_ = mc.Database(dbName).Drop(context.Background())
	})

	cfg := baseConnectorConfig(t, "live-test", dbName, "default_docs", "grp-live")
	cfg.Dcp.Scopes = []dcpConfig.ScopeFilter{
		{Name: "_default", Collections: []string{"_default"}},
		{Name: "shop", Collections: []string{"orders"}},
	}
	cfg.MongoDB.CollectionMapping = map[string]string{
		"_default":    "default_docs",
		"shop.orders": "shop_orders",
	}
	cfg.MongoDB.Batch.MessageCountLimit = 25
	cfg.MongoDB.Batch.TickerDuration = 100 * time.Millisecond
	cfg.MongoDB.Batch.ConcurrentRequest = 4

	conn, err := dcpmongodb.NewConnectorBuilder(cfg).
		SetBatchMapper(func(batch *models.Batch) [][]mongodb.Model {
			out := make([][]mongodb.Model, len(batch.Items))
			for i := range batch.Items {
				it := &batch.Items[i]
				docID := string(it.Key)
				if it.Kind == models.BatchEventDeletion || it.Kind == models.BatchEventExpiration {
					out[i] = []mongodb.Model{&mongodb.Raw{
						ID:        docID,
						Document:  bson.M{"_id": docID},
						Operation: mongodb.Delete,
					}}
					continue
				}
				var payload bson.M
				if err := json.Unmarshal(it.Value, &payload); err != nil {
					continue
				}
				if strings.HasPrefix(docID, "partial:") {
					out[i] = []mongodb.Model{&mongodb.Raw{
						ID:         docID,
						Filter:     bson.M{"_id": docID},
						Update:     bson.M{"$set": bson.M{"patched": payload["patched"], "tag": "via-update-one"}},
						Operation:  mongodb.Upsert,
						Idempotent: true,
					}}
					continue
				}
				payload["_id"] = docID
				out[i] = []mongodb.Model{&mongodb.Raw{
					ID:        docID,
					Document:  payload,
					Operation: mongodb.Upsert,
				}}
			}
			return out
		}).
		Build()
	require.NoError(t, err)
	stop := startConnectorAsync(t, conn)

	// 1. Hot-key ordering: 25 rapid sequential mutations to the same key.
	for v := 1; v <= 25; v++ {
		_, err := defaultCBColl.Upsert("hot-key-1", map[string]any{"version": v}, nil)
		require.NoError(t, err)
	}

	// 2. Live mutation + delete + TTL expiration.
	_, err = defaultCBColl.Upsert("delete-me", map[string]any{"state": "alive"}, nil)
	require.NoError(t, err)
	_, err = defaultCBColl.Upsert("expire-me", map[string]any{"state": "ephemeral"}, &gocb.UpsertOptions{
		Expiry: 2 * time.Second,
	})
	require.NoError(t, err)

	// 3. Partial $set UpdateOneModel upsert.
	_, err = defaultCBColl.Upsert("partial:1", map[string]any{"patched": "yes"}, nil)
	require.NoError(t, err)

	// 4. Multi-collection shop.orders routing.
	for i := range 10 {
		_, err := ordersCBColl.Upsert(fmt.Sprintf("order-%d", i), map[string]any{"amount": (i + 1) * 10}, nil)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		var doc bson.M
		if err := defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "hot-key-1"}).Decode(&doc); err != nil {
			return false
		}
		ver, ok := doc["version"]
		if !ok || fmt.Sprint(ver) != "25" {
			return false
		}
		nOrders, err := ordersMongoColl.CountDocuments(context.Background(), bson.M{})
		return err == nil && nOrders == 10
	}, 30*time.Second, 200*time.Millisecond)

	// Verify partial $set document.
	var partialDoc bson.M
	require.NoError(t, defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "partial:1"}).Decode(&partialDoc))
	assert.Equal(t, "yes", partialDoc["patched"])
	assert.Equal(t, "via-update-one", partialDoc["tag"])

	// Now delete "delete-me", wait for "expire-me" 2s TTL and trigger Couchbase lazy expiry with Get,
	// and verify both disappear from MongoDB.
	require.Eventually(t, func() bool {
		errDel := defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "delete-me"}).Err()
		errExp := defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "expire-me"}).Err()
		return errDel == nil && errExp == nil
	}, 15*time.Second, 100*time.Millisecond)
	_, err = defaultCBColl.Remove("delete-me", nil)
	require.NoError(t, err)

	time.Sleep(2500 * time.Millisecond)
	_, _ = defaultCBColl.Get("expire-me", nil)

	require.Eventually(t, func() bool {
		_, _ = defaultCBColl.Get("expire-me", nil)
		errDel := defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "delete-me"}).Err()
		errExp := defaultMongoColl.FindOne(context.Background(), bson.M{"_id": "expire-me"}).Err()
		return errors.Is(errDel, mongo.ErrNoDocuments) && errors.Is(errExp, mongo.ErrNoDocuments)
	}, 30*time.Second, 250*time.Millisecond)

	stop()
}

type e2eSinkHandler struct {
	mu        sync.Mutex
	successes []string
	errors    []*bulk.SinkResponseContext
}

func (h *e2eSinkHandler) OnSuccess(ctx *bulk.SinkResponseContext) {
	h.mu.Lock()
	if raw, ok := ctx.Model.(*mongodb.Raw); ok {
		h.successes = append(h.successes, raw.ID)
	}
	h.mu.Unlock()
}

func (h *e2eSinkHandler) OnError(ctx *bulk.SinkResponseContext) {
	h.mu.Lock()
	h.errors = append(h.errors, ctx)
	h.mu.Unlock()
}

func TestSinkResponseHandlerPerDocumentErrorIsolation(t *testing.T) {
	flushBucket(t, "live-test")
	mc := newMongoClient(t)
	cluster := newCouchbaseCluster(t)
	bucket := cluster.Bucket("live-test")
	require.NoError(t, bucket.WaitUntilReady(15*time.Second, nil))
	cbColl := bucket.DefaultCollection()

	dbName := fmt.Sprintf("e2e_handler_%d", time.Now().UnixNano())
	collName := "validated_items"
	db := mc.Database(dbName)
	t.Cleanup(func() {
		_ = db.Drop(context.Background())
	})

	// Create MongoDB collection with JSON schema requiring positive integer amount.
	validator := bson.M{
		"$jsonSchema": bson.M{
			"bsonType": "object",
			"required": []string{"amount"},
			"properties": bson.M{
				"amount": bson.M{"bsonType": []string{"int", "long", "double"}, "minimum": 1},
			},
		},
	}
	require.NoError(t, db.CreateCollection(context.Background(), collName, options.CreateCollection().SetValidator(validator)))
	coll := db.Collection(collName)

	// Seed 5 valid docs + 1 schema-violating doc before starting the connector so they arrive in the same batch.
	for i := range 5 {
		_, err := cbColl.Upsert(fmt.Sprintf("valid-%d", i), map[string]any{"amount": i + 10}, nil)
		require.NoError(t, err)
	}
	_, err := cbColl.Upsert("invalid-doc", map[string]any{"amount": -5}, nil)
	require.NoError(t, err)

	handler := &e2eSinkHandler{}
	cfg := baseConnectorConfig(t, "live-test", dbName, collName, "grp-handler")
	cfg.MongoDB.Batch.ConcurrentRequest = 2

	conn, err := dcpmongodb.NewConnectorBuilder(cfg).
		SetSinkResponseHandler(handler).
		Build()
	require.NoError(t, err)
	stop := startConnectorAsync(t, conn)

	require.Eventually(t, func() bool {
		n, err := coll.CountDocuments(context.Background(), bson.M{})
		handler.mu.Lock()
		errCount := len(handler.errors)
		handler.mu.Unlock()
		return err == nil && n == 5 && errCount == 1
	}, 30*time.Second, 200*time.Millisecond)

	handler.mu.Lock()
	require.Len(t, handler.errors, 1)
	assert.Contains(t, handler.errors[0].Err.Error(), "code 121")
	assert.GreaterOrEqual(t, len(handler.successes), 5)
	handler.mu.Unlock()

	assert.Equal(t, uint64(1), conn.GetBulk().SnapshotMetrics().SinkHandlerErrorsTotal)
	stop()
}

func TestFiniteModeAndManualCheckpointResume(t *testing.T) {
	flushBucket(t, "live-test")
	flushBucket(t, "checkpoint-bucket-name")

	mc := newMongoClient(t)
	cluster := newCouchbaseCluster(t)
	bucket := cluster.Bucket("live-test")
	require.NoError(t, bucket.WaitUntilReady(15*time.Second, nil))
	cbColl := bucket.DefaultCollection()

	dbName := fmt.Sprintf("e2e_finite_%d", time.Now().UnixNano())
	collName := "finite_docs"
	coll := mc.Database(dbName).Collection(collName)
	t.Cleanup(func() {
		_ = mc.Database(dbName).Drop(context.Background())
	})

	for i := range 20 {
		_, err := cbColl.Upsert(fmt.Sprintf("phase1-%d", i), map[string]any{"phase": 1, "n": i}, nil)
		require.NoError(t, err)
	}

	groupName := fmt.Sprintf("grp-finite-%d", time.Now().UnixNano())
	buildFiniteCfg := func() config.Config {
		cfg := baseConnectorConfig(t, "live-test", dbName, collName, groupName)
		cfg.Dcp.Dcp.Mode = dcpConfig.DcpModeFinite
		cfg.Dcp.Checkpoint.Type = "manual"
		cfg.Dcp.Metadata = dcpConfig.Metadata{
			Type: dcpConfig.MetadataTypeCouchbase,
			Config: map[string]string{
				"bucket":     "checkpoint-bucket-name",
				"scope":      "_default",
				"collection": "_default",
			},
		}
		return cfg
	}

	// Phase 1: finite connector drains initial 20 docs, commits checkpoints, and exits cleanly.
	conn1, err := dcpmongodb.NewConnectorBuilder(buildFiniteCfg()).Build()
	require.NoError(t, err)
	conn1.Start()
	conn1.Close()

	n1, err := coll.CountDocuments(context.Background(), bson.M{})
	require.NoError(t, err)
	assert.Equal(t, int64(20), n1)

	// Insert 10 more docs for phase 2.
	for i := range 10 {
		_, err := cbColl.Upsert(fmt.Sprintf("phase2-%d", i), map[string]any{"phase": 2, "n": i}, nil)
		require.NoError(t, err)
	}

	// Phase 2: resumes from saved checkpoint and processes ONLY the 10 new docs.
	var phase2Mapped atomic.Int32
	conn2, err := dcpmongodb.NewConnectorBuilder(buildFiniteCfg()).
		SetMapper(func(ev couchbase.Event) []mongodb.Model {
			phase2Mapped.Add(1)
			return dcpmongodb.DefaultMapper(ev)
		}).
		Build()
	require.NoError(t, err)
	conn2.Start()
	conn2.Close()

	n2, err := coll.CountDocuments(context.Background(), bson.M{})
	require.NoError(t, err)
	assert.Equal(t, int64(30), n2)
	assert.Equal(t, int32(10), phase2Mapped.Load(), "phase 2 should resume from checkpoint and process only new docs")
}

func TestCouchbaseMembershipRebalance(t *testing.T) {
	flushBucket(t, "live-test")
	flushBucket(t, "checkpoint-bucket-name")

	mc := newMongoClient(t)
	cluster := newCouchbaseCluster(t)
	bucket := cluster.Bucket("live-test")
	require.NoError(t, bucket.WaitUntilReady(15*time.Second, nil))
	cbColl := bucket.DefaultCollection()

	dbName := fmt.Sprintf("e2e_rebal_%d", time.Now().UnixNano())
	collName := "rebal_docs"
	coll := mc.Database(dbName).Collection(collName)
	t.Cleanup(func() {
		_ = mc.Database(dbName).Drop(context.Background())
	})

	groupName := fmt.Sprintf("grp-rebal-%d", time.Now().UnixNano())
	makePodCfg := func() config.Config {
		cfg := baseConnectorConfig(t, "live-test", dbName, collName, groupName)
		cfg.Dcp.Dcp.Group.Membership = dcpConfig.DCPGroupMembership{
			Type:           dcpConfig.MembershipTypeCouchbase,
			RebalanceDelay: 2 * time.Second,
			Config: map[string]string{
				"bucket":             "checkpoint-bucket-name",
				"scope":              "_default",
				"collection":         "_default",
				"heartbeatInterval":  "1s",
				"heartbeatTolerance": "3s",
				"monitorInterval":    "1s",
			},
		}
		cfg.Dcp.Metadata = dcpConfig.Metadata{
			Type: dcpConfig.MetadataTypeCouchbase,
			Config: map[string]string{
				"bucket":     "checkpoint-bucket-name",
				"scope":      "_default",
				"collection": "_default",
			},
		}
		return cfg
	}

	pod1, err := dcpmongodb.NewConnectorBuilder(makePodCfg()).Build()
	require.NoError(t, err)
	stop1 := startConnectorAsync(t, pod1)

	pod2, err := dcpmongodb.NewConnectorBuilder(makePodCfg()).Build()
	require.NoError(t, err)
	stop2 := startConnectorAsync(t, pod2)

	// Stream first 50 docs across both pods.
	for i := range 50 {
		_, err := cbColl.Upsert(fmt.Sprintf("rebal-a-%d", i), map[string]any{"idx": i}, nil)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		n, err := coll.CountDocuments(context.Background(), bson.M{})
		return err == nil && n >= 50
	}, 30*time.Second, 200*time.Millisecond)

	// Scale down pod 2 to trigger Couchbase membership rebalance onto pod 1, then stream 50 more docs.
	stop2()
	for i := range 50 {
		_, err := cbColl.Upsert(fmt.Sprintf("rebal-b-%d", i), map[string]any{"idx": 50 + i}, nil)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		n, err := coll.CountDocuments(context.Background(), bson.M{})
		return err == nil && n == 100
	}, 45*time.Second, 250*time.Millisecond)

	stop1()
}

type toggleBlackholeProxy struct {
	ln        net.Listener
	target    string
	blackhole atomic.Bool
	wg        sync.WaitGroup
	mu        sync.Mutex
	conns     []net.Conn
}

func startBlackholeProxy(t *testing.T, target string) *toggleBlackholeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	p := &toggleBlackholeProxy{ln: ln, target: target}
	p.wg.Add(1)
	go p.serve()
	t.Cleanup(p.Close)
	return p
}

func (p *toggleBlackholeProxy) addr() string { return p.ln.Addr().String() }

func (p *toggleBlackholeProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
}

func (p *toggleBlackholeProxy) serve() {
	defer p.wg.Done()
	for {
		clientConn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.track(clientConn)
		p.wg.Add(1)
		go func(cc net.Conn) {
			defer p.wg.Done()
			defer func() { _ = cc.Close() }()
			up, err := net.DialTimeout("tcp", p.target, 5*time.Second)
			if err != nil {
				return
			}
			p.track(up)
			defer func() { _ = up.Close() }()

			done := make(chan struct{})
			go func() {
				defer close(done)
				buf := make([]byte, 32*1024)
				for {
					n, rErr := up.Read(buf)
					if n > 0 && !p.blackhole.Load() {
						if _, wErr := cc.Write(buf[:n]); wErr != nil {
							return
						}
					}
					if rErr != nil {
						return
					}
				}
			}()

			buf := make([]byte, 32*1024)
			for {
				n, rErr := cc.Read(buf)
				if n > 0 && !p.blackhole.Load() {
					if _, wErr := up.Write(buf[:n]); wErr != nil {
						break
					}
				}
				if rErr != nil {
					break
				}
			}
			_ = up.Close()
			<-done
		}(clientConn)
	}
}

func (p *toggleBlackholeProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func TestBoundedShutdownOnBlackholedMongoDB(t *testing.T) {
	flushBucket(t, "live-test")
	cluster := newCouchbaseCluster(t)
	bucket := cluster.Bucket("live-test")
	require.NoError(t, bucket.WaitUntilReady(15*time.Second, nil))
	cbColl := bucket.DefaultCollection()

	target := strings.TrimPrefix(strings.TrimPrefix(mongoURI(), "mongodb://"), "mongodb+srv://")
	if idx := strings.IndexByte(target, '/'); idx >= 0 {
		target = target[:idx]
	}
	proxy := startBlackholeProxy(t, target)

	direct := true
	dbName := fmt.Sprintf("e2e_blackhole_%d", time.Now().UnixNano())
	cfg := baseConnectorConfig(t, "live-test", dbName, "bh_docs", "grp-blackhole")
	cfg.MongoDB.Connection.URI = "mongodb://" + proxy.addr()
	cfg.MongoDB.Connection.Direct = &direct
	cfg.MongoDB.Batch.MessageCountLimit = 5
	cfg.MongoDB.Batch.TickerDuration = 100 * time.Millisecond
	cfg.MongoDB.Batch.ConcurrentRequest = 2
	cfg.MongoDB.Timeouts.BulkRequestTimeoutMS = 60000 // Long request timeout to prove shutdown drain timer bounds Close().
	cfg.MongoDB.Timeouts.SocketTimeoutMS = 60000

	conn, err := dcpmongodb.NewConnectorBuilder(cfg).Build()
	require.NoError(t, err)

	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		conn.Start()
	}()

	// Wait briefly for DCP stream to open, then enable blackhole and write mutations.
	time.Sleep(1500 * time.Millisecond)
	proxy.blackhole.Store(true)
	for i := range 10 {
		_, err := cbColl.Upsert("bh-"+strconv.Itoa(i), map[string]any{"v": i}, nil)
		require.NoError(t, err)
	}

	// Give the connector time to enter an in-flight BulkWrite against the blackhole proxy.
	time.Sleep(1 * time.Second)

	closeStart := time.Now()
	conn.Close()
	select {
	case <-startDone:
	case <-time.After(25 * time.Second):
		t.Fatal("connector did not exit within bounded shutdown window on blackholed MongoDB")
	}
	elapsed := time.Since(closeStart)
	t.Logf("bounded shutdown on blackholed MongoDB completed in %s", elapsed)
	assert.Less(t, elapsed, 22*time.Second, "shutdown should be bounded by the 15s drain timer rather than 60s request timeout")
}
