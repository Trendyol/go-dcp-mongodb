package bulk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp-mongodb/mongodb/client"
	"github.com/Trendyol/go-dcp/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultDisconnectTimeout      = 5 * time.Second
	canceledDisconnectTimeout     = 2 * time.Second
	tracerName                    = "github.com/Trendyol/go-dcp-mongodb"
	statusSuccess                 = "success"
	statusError                   = "error"
	maxByteEstimateRecursionDepth = 8
)

var tracer = otel.Tracer(tracerName)

// Options configures optional overrides for constructing a Bulk processor.
type Options struct {
	Client              *mongo.Client
	DatabaseWriter      DatabaseWriter
	SinkResponseHandler SinkResponseHandler
	MetricsRecorder     mongodb.MetricsRecorder
}

type preparedOp struct {
	collection  string
	orderingKey string
	model       mongodb.Model
	args        *mongodb.ExecArgs
	writeModel  mongo.WriteModel
	opType      mongodb.OperationType
	estBytes    int64
	idempotent  bool
	isDelete    bool
}

// Bulk manages pipelined, per-key ordered MongoDB BulkWrite execution, retries, and DCP acking.
type Bulk struct {
	client                 *mongo.Client
	writer                 DatabaseWriter
	collectionMapping      map[string]string
	defaultCollection      string
	shardKeys              []string
	dcpCheckpointCommit    func()
	sinkResponseHandler    SinkResponseHandler
	metricsRecorder        mongodb.MetricsRecorder
	metrics                *bulkMetrics
	pipeline               *bulkPipeline
	reqCtx                 context.Context
	reqCancel              context.CancelFunc
	commitMu               sync.Mutex
	closeOnce              sync.Once
	batchMessageCountLimit int
	batchByteSizeLimit     int
	concurrentRequest      int
	maxBulkWriteOps        int
	bulkRequestTimeout     time.Duration
	maxRetries             int
	minRetryDelay          time.Duration
	maxRetryDelay          time.Duration
	ordered                bool
	manualCheckpoint       bool
	pendingCommit          atomic.Bool
	rebalancing            atomic.Bool
	shuttingDown           atomic.Bool
	explicitClose          atomic.Bool
	closed                 atomic.Bool
	canceled               atomic.Bool
}

// NewBulk creates a Bulk processor with a managed MongoDB client.
func NewBulk(cfg *config.Config, dcpCheckpointCommit func()) (*Bulk, error) {
	return NewBulkWithOptions(cfg, dcpCheckpointCommit, Options{})
}

// NewBulkWithOptions creates a Bulk processor with optional custom client, writer, or SinkResponseHandler.
func NewBulkWithOptions(cfg *config.Config, dcpCheckpointCommit func(), opts Options) (*Bulk, error) {
	if cfg == nil {
		return nil, errors.New("config cannot be nil")
	}

	cp := cfg.Clone()
	cp.ApplyDefaults()

	byteSizeLimit, err := cp.MongoDB.Batch.ParseByteSizeLimit()
	if err != nil {
		return nil, fmt.Errorf("invalid byteSizeLimit: %w", err)
	}

	var mongoClient *mongo.Client
	var writer DatabaseWriter

	switch {
	case opts.DatabaseWriter != nil:
		mongoClient = opts.Client
		writer = opts.DatabaseWriter
	case opts.Client != nil:
		mongoClient = opts.Client
		writer = newMongoDatabaseWriter(mongoClient, cp.MongoDB.Connection.Database, false)
	default:
		mongoClient, err = client.NewMongoClient(cp.MongoDB)
		if err != nil {
			return nil, err
		}
		writer = newMongoDatabaseWriter(mongoClient, cp.MongoDB.Connection.Database, true)
	}

	if initHandler, ok := opts.SinkResponseHandler.(SinkResponseHandlerInit); ok {
		initHandler.OnInit(&SinkResponseHandlerInitContext{Config: cp})
	}

	reqCtx, reqCancel := context.WithCancel(context.Background())

	b := &Bulk{
		client:                 mongoClient,
		writer:                 writer,
		collectionMapping:      maps.Clone(cp.MongoDB.CollectionMapping),
		defaultCollection:      strings.TrimSpace(cp.MongoDB.Collection),
		shardKeys:              slices.Clone(cp.MongoDB.ShardKeys),
		dcpCheckpointCommit:    dcpCheckpointCommit,
		sinkResponseHandler:    opts.SinkResponseHandler,
		metricsRecorder:        opts.MetricsRecorder,
		metrics:                newBulkMetrics(),
		reqCtx:                 reqCtx,
		reqCancel:              reqCancel,
		batchMessageCountLimit: cp.MongoDB.Batch.MessageCountLimit,
		batchByteSizeLimit:     byteSizeLimit,
		concurrentRequest:      cp.MongoDB.Batch.ConcurrentRequest,
		maxBulkWriteOps:        cp.MongoDB.Batch.MaxBulkWriteOps,
		bulkRequestTimeout:     time.Duration(cp.MongoDB.Timeouts.BulkRequestTimeoutMS) * time.Millisecond,
		maxRetries:             cp.MongoDB.RetryPolicy.EffectiveMaxRetries(),
		minRetryDelay:          cp.MongoDB.RetryPolicy.MinRetryDelay,
		maxRetryDelay:          cp.MongoDB.RetryPolicy.MaxRetryDelay,
		ordered:                cp.MongoDB.IsOrdered(),
		manualCheckpoint:       strings.EqualFold(strings.TrimSpace(cp.Dcp.Checkpoint.Type), "manual"),
	}

	if b.concurrentRequest > 1 {
		b.pipeline = newBulkPipeline(b.concurrentRequest, b.batchMessageCountLimit)
	}

	return b, nil
}

// GetMongoClient returns the underlying *mongo.Client (nil if only a custom DatabaseWriter was injected).
func (b *Bulk) GetMongoClient() *mongo.Client {
	if b == nil {
		return nil
	}
	return b.client
}

// IsClosed reports whether Close has been called.
func (b *Bulk) IsClosed() bool {
	return b == nil || b.closed.Load()
}

// IsStopping reports whether graceful shutdown or explicit close has started.
func (b *Bulk) IsStopping() bool {
	return b == nil || b.shuttingDown.Load() || b.explicitClose.Load() || b.canceled.Load()
}

// MarkShuttingDown marks the processor as entering graceful shutdown.
func (b *Bulk) MarkShuttingDown() {
	if b != nil {
		b.shuttingDown.Store(true)
	}
}

// MarkExplicitClose marks that the caller explicitly invoked Connector.Close().
func (b *Bulk) MarkExplicitClose() {
	if b != nil {
		b.explicitClose.Store(true)
	}
}

// Cancel immediately cancels in-flight MongoDB requests and wakes any blocked pipeline waiters.
func (b *Bulk) Cancel() {
	if b == nil {
		return
	}
	b.canceled.Store(true)
	if b.reqCancel != nil {
		b.reqCancel()
	}
	if b.pipeline != nil {
		b.pipeline.cancel()
	}
}

// PrepareStartRebalancing marks the processor as entering a rebalance pause.
func (b *Bulk) PrepareStartRebalancing() {
	if b != nil {
		b.rebalancing.Store(true)
	}
}

// PrepareEndRebalancing clears the rebalance pause flag before resuming DCP streams.
func (b *Bulk) PrepareEndRebalancing() {
	if b != nil {
		b.rebalancing.Store(false)
	}
}

// Drain waits until all in-flight batches and pending FIFO acks have finished.
func (b *Bulk) Drain() {
	if b == nil || b.pipeline == nil {
		return
	}
	b.pipeline.drain(b, true)
}

// TakeFatalErr drains the pipeline and returns any deferred fatal error recorded during shutdown.
func (b *Bulk) TakeFatalErr() any {
	if b == nil || b.pipeline == nil {
		return nil
	}
	return b.pipeline.drainErr()
}

// FlushPendingCommit flushes any pending manual checkpoint commit synchronously.
func (b *Bulk) FlushPendingCommit() {
	if b == nil || !b.manualCheckpoint || b.dcpCheckpointCommit == nil {
		return
	}
	if !b.pendingCommit.Swap(false) {
		return
	}
	b.commitMu.Lock()
	b.dcpCheckpointCommit()
	b.commitMu.Unlock()
}

func (b *Bulk) onBatchAcked(commitFn func()) {
	if !b.manualCheckpoint {
		return
	}
	b.pendingCommit.Store(true)
	if commitFn != nil {
		b.commitMu.Lock()
		if b.pendingCommit.Swap(false) {
			commitFn()
		}
		b.commitMu.Unlock()
		return
	}
	b.FlushPendingCommit()
}

// Close drains in-flight work, commits any pending manual checkpoint, closes handlers, and disconnects MongoDB.
func (b *Bulk) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		if b.pipeline != nil {
			b.pipeline.wake()
			b.pipeline.drain(b, false)
		}
		b.FlushPendingCommit()
		if b.reqCancel != nil {
			b.reqCancel()
		}
		if closer, ok := b.sinkResponseHandler.(SinkResponseHandlerCloser); ok {
			closer.Close()
		}
		if b.writer != nil {
			timeout := defaultDisconnectTimeout
			if b.canceled.Load() {
				timeout = canceledDisconnectTimeout
			}
			discCtx, discCancel := context.WithTimeout(context.Background(), timeout)
			defer discCancel()
			if err := b.writer.Disconnect(discCtx); err != nil {
				logger.Log.Error(
					"failed to disconnect mongodb client",
					"error", config.SanitizeCredentialsInText(err.Error()),
				)
			}
		}
	})
}

// RecordMapperDuration observes micro-batch mapper latency.
func (b *Bulk) RecordMapperDuration(dur time.Duration) {
	if b != nil && b.metrics != nil {
		b.metrics.mapperDuration.observe(dur.Seconds())
	}
}

// RecordSkippedEvents increments the skipped DCP event counter.
func (b *Bulk) RecordSkippedEvents(n uint64) {
	if b != nil && b.metrics != nil && n > 0 {
		b.metrics.skippedEventsTotal.Add(n)
	}
}

// SnapshotMetrics returns a point-in-time snapshot of all MongoDB connector metrics.
func (b *Bulk) SnapshotMetrics() MetricsSnapshot {
	if b == nil || b.metrics == nil {
		return MetricsSnapshot{
			BatchDuration:     emptyHistogramSnapshot(DurationHistogramBuckets),
			BatchSize:         emptyHistogramSnapshot(BatchSizeHistogramBuckets),
			BatchBytes:        emptyHistogramSnapshot(BatchBytesHistogramBuckets),
			BulkWriteDuration: emptyHistogramSnapshot(DurationHistogramBuckets),
			MapperDuration:    emptyHistogramSnapshot(DurationHistogramBuckets),
			WriteErrorsByClass: map[string]uint64{
				errClassTimeout:       0,
				errClassNetwork:       0,
				errClassPrimaryChange: 0,
				errClassDuplicateKey:  0,
				errClassWriteConcern:  0,
				errClassValidation:    0,
				errClassAuth:          0,
				errClassOther:         0,
			},
		}
	}

	writes, updates, deletes := b.metrics.snapshotMaps()
	var inFlightBatches, pendingAcks int64
	var slotWaits, keyConflictWaits uint64
	if b.pipeline != nil {
		inFlightBatches = int64(b.pipeline.inFlightCount())
		pendingAcks = int64(b.pipeline.pendingCount())
		slotWaits = b.pipeline.slotWaitTotal.Load()
		keyConflictWaits = b.pipeline.keyConflictWaitTotal.Load()
	}

	return MetricsSnapshot{
		ProcessLatencyMs:            b.metrics.processLatencyMs.Load(),
		BulkRequestProcessLatencyMs: b.metrics.bulkRequestProcessLatencyMs.Load(),
		BulkRequestSize:             b.metrics.bulkRequestSize.Load(),
		BulkRequestByteSize:         b.metrics.bulkRequestByteSize.Load(),
		UpdateOpsByCollectionStatus: updates,
		DeleteOpsByCollectionStatus: deletes,
		BatchFlushesSuccess:         b.metrics.batchFlushesSuccess.Load(),
		BatchFlushesError:           b.metrics.batchFlushesError.Load(),
		BatchDuration:               b.metrics.batchDuration.snapshot(),
		BatchSize:                   b.metrics.batchSize.snapshot(),
		BatchBytes:                  b.metrics.batchBytes.snapshot(),
		BulkWriteDuration:           b.metrics.bulkWriteDuration.snapshot(),
		MapperDuration:              b.metrics.mapperDuration.snapshot(),
		WritesByCollectionOp:        writes,
		RetriedWritesTotal:          b.metrics.retriedWritesTotal.Load(),
		WriteErrorsByClass: map[string]uint64{
			errClassTimeout:       b.metrics.errTimeout.Load(),
			errClassNetwork:       b.metrics.errNetwork.Load(),
			errClassPrimaryChange: b.metrics.errPrimaryChange.Load(),
			errClassDuplicateKey:  b.metrics.errDuplicateKey.Load(),
			errClassWriteConcern:  b.metrics.errWriteConcern.Load(),
			errClassValidation:    b.metrics.errValidation.Load(),
			errClassAuth:          b.metrics.errAuth.Load(),
			errClassOther:         b.metrics.errOther.Load(),
		},
		SkippedEventsTotal:     b.metrics.skippedEventsTotal.Load(),
		InFlightBatches:        inFlightBatches,
		InFlightRequests:       b.metrics.inFlightRequests.Load(),
		PendingAcks:            pendingAcks,
		SlotWaitsTotal:         slotWaits,
		KeyConflictWaitsTotal:  keyConflictWaits,
		SinkHandlerErrorsTotal: b.metrics.sinkHandlerErrorsTotal.Load(),
	}
}

// ProcessBatch processes one go-dcp micro-batch synchronously (concurrentRequest==1)
// or through the ordered pipelined worker pool (concurrentRequest>1).
func (b *Bulk) ProcessBatch(
	count int,
	getItem func(i int) (eventTime time.Time, scopeName, collectionName string, actions []mongodb.Model),
	ackFn func(),
	commitFn func(),
) {
	if b == nil || count <= 0 || b.IsClosed() || b.rebalancing.Load() {
		return
	}
	if b.pipeline == nil {
		b.processBatchSync(count, getItem, ackFn, commitFn)
		return
	}
	b.processBatchAsync(count, getItem, ackFn, commitFn)
}

func (b *Bulk) processBatchSync(
	count int,
	getItem func(i int) (eventTime time.Time, scopeName, collectionName string, actions []mongodb.Model),
	ackFn func(),
	commitFn func(),
) {
	if b.IsClosed() || b.canceled.Load() || b.reqCtx.Err() != nil {
		return
	}

	items := make([]preparedOp, 0, count)
	var byteSize int64
	var latestEventTime time.Time

	for i := range count {
		evTime, scopeName, collName, actions := getItem(i)
		if evTime.After(latestEventTime) {
			latestEventTime = evTime
		}
		for _, action := range actions {
			op, err := b.prepareOp(action, scopeName, collName)
			if err != nil {
				b.handleFatalOrStop(err)
				return
			}
			if op.writeModel == nil {
				continue
			}
			items = append(items, op)
			byteSize += op.estBytes
		}
	}

	if b.IsClosed() || b.canceled.Load() || b.reqCtx.Err() != nil {
		return
	}

	if len(items) == 0 {
		if ackFn != nil {
			ackFn()
		}
		b.onBatchAcked(commitFn)
		return
	}

	err := b.executeBatch(items, byteSize, latestEventTime)
	if err != nil {
		if errors.Is(err, context.Canceled) || b.canceled.Load() || b.reqCtx.Err() != nil {
			return
		}
		b.handleFatalOrStop(err)
		return
	}

	if ackFn != nil {
		ackFn()
	}
	b.onBatchAcked(commitFn)
}

func (b *Bulk) processBatchAsync(
	count int,
	getItem func(i int) (eventTime time.Time, scopeName, collectionName string, actions []mongodb.Model),
	ackFn func(),
	commitFn func(),
) {
	if !b.pipeline.beginMapping(b) {
		return
	}
	mappingReleased := false
	defer func() {
		if !mappingReleased {
			b.pipeline.endMapping()
		}
	}()

	slot, ok := b.pipeline.acquireSlot(b, count)
	if !ok {
		return
	}

	for i := range count {
		evTime, scopeName, collName, actions := getItem(i)
		for _, action := range actions {
			op, err := b.prepareOp(action, scopeName, collName)
			if err != nil {
				b.pipeline.recycleSlot(slot, b.batchMessageCountLimit)
				b.handleFatalOrStop(err)
				return
			}
			if op.writeModel == nil {
				continue
			}
			slot.add(op, evTime)
		}
	}

	if len(slot.items) == 0 {
		b.pipeline.recycleSlot(slot, b.batchMessageCountLimit)
		mappingReleased = true
		b.pipeline.endMapping()
		b.pipeline.submitEmpty(b, ackFn, commitFn)
		return
	}

	mappingReleased = true
	b.pipeline.submit(b, slot, ackFn, commitFn, true)
}

func (b *Bulk) handleFatalOrStop(err error) {
	if b.IsStopping() || b.IsClosed() {
		return
	}
	panic(err)
}

func (b *Bulk) executeBatchSafe(items []preparedOp, byteSize int64, latestEventTime time.Time) (panicVal any, canceled bool) {
	defer func() {
		if r := recover(); r != nil {
			panicVal = r
		}
	}()
	err := b.executeBatch(items, byteSize, latestEventTime)
	if err != nil {
		if errors.Is(err, context.Canceled) || b.canceled.Load() || b.reqCtx.Err() != nil {
			return nil, true
		}
		return err, false
	}
	return nil, false
}

func (b *Bulk) resolveCollectionName(scopeName, collectionName, explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, nil
	}
	if scopeName != "" && collectionName != "" {
		if dst, exists := b.collectionMapping[scopeName+"."+collectionName]; exists && strings.TrimSpace(dst) != "" {
			return dst, nil
		}
	}
	if collectionName != "" {
		if dst, exists := b.collectionMapping[collectionName]; exists && strings.TrimSpace(dst) != "" {
			return dst, nil
		}
	}
	if b.defaultCollection != "" {
		return b.defaultCollection, nil
	}
	return "", fmt.Errorf("there is no collection mapping for couchbase collection: %s", collectionName)
}

func (b *Bulk) prepareOp(model mongodb.Model, scopeName, collectionName string) (preparedOp, error) {
	if model == nil {
		return preparedOp{}, nil
	}
	args := model.Convert()
	if args == nil {
		return preparedOp{}, nil
	}

	mongoColl, err := b.resolveCollectionName(scopeName, collectionName, args.MongoCollection)
	if err != nil {
		return preparedOp{}, err
	}

	writeModel, opType, idempotent, isDelete, err := b.buildWriteModel(args)
	if err != nil {
		return preparedOp{}, err
	}

	effID := args.EffectiveID()
	orderingKey := ""
	if effID != "" {
		orderingKey = mongoColl + "\x00" + effID
	}

	return preparedOp{
		collection:  mongoColl,
		orderingKey: orderingKey,
		model:       model,
		args:        args,
		writeModel:  writeModel,
		opType:      opType,
		estBytes:    estimateExecArgsSize(args),
		idempotent:  idempotent,
		isDelete:    isDelete,
	}, nil
}

func isInherentlyIdempotentWriteModel(wm mongo.WriteModel) bool {
	switch wm.(type) {
	case *mongo.ReplaceOneModel, *mongo.DeleteOneModel, *mongo.DeleteManyModel:
		return true
	default:
		return false
	}
}

func classifyWriteModel(wm mongo.WriteModel, fallback mongodb.OperationType) (mongodb.OperationType, bool) {
	switch wm.(type) {
	case *mongo.DeleteOneModel, *mongo.DeleteManyModel:
		return mongodb.Delete, true
	case *mongo.InsertOneModel:
		if fallback != "" {
			return fallback, false
		}
		return mongodb.InsertOnly, false
	case *mongo.ReplaceOneModel:
		if fallback != "" {
			return fallback, false
		}
		return mongodb.Upsert, false
	case *mongo.UpdateOneModel, *mongo.UpdateManyModel:
		if fallback != "" {
			return fallback, false
		}
		return mongodb.Update, false
	default:
		if fallback != "" {
			return fallback, false
		}
		return "raw", false
	}
}

func (b *Bulk) buildWriteModel(args *mongodb.ExecArgs) (mongo.WriteModel, mongodb.OperationType, bool, bool, error) {
	if args.WriteModel != nil {
		opType, isDel := classifyWriteModel(args.WriteModel, args.Operation)
		idempotent := args.Idempotent || isInherentlyIdempotentWriteModel(args.WriteModel)
		return args.WriteModel, opType, idempotent, isDel, nil
	}

	switch args.Operation {
	case mongodb.Delete:
		filter := b.resolveFilter(args)
		if len(filter) == 0 {
			return nil, mongodb.Delete, true, true, errors.New("delete operation requires _id or explicit filter")
		}
		return mongo.NewDeleteOneModel().SetFilter(filter), mongodb.Delete, true, true, nil

	case mongodb.InsertOnly:
		doc := ensureDocWithID(args.ID, args.Document)
		if len(doc) == 0 {
			return nil, mongodb.InsertOnly, args.Idempotent, false, errors.New("insert_only operation requires non-empty document")
		}
		return mongo.NewInsertOneModel().SetDocument(doc), mongodb.InsertOnly, args.Idempotent, false, nil

	case mongodb.Update, mongodb.Upsert:
		if args.Update != nil {
			filter := b.resolveFilter(args)
			if len(filter) == 0 {
				return nil, args.Operation, args.Idempotent, false, errors.New("update operation requires _id or explicit filter")
			}
			wm := mongo.NewUpdateOneModel().
				SetFilter(filter).
				SetUpdate(args.Update).
				SetUpsert(args.Operation == mongodb.Upsert)
			return wm, args.Operation, args.Idempotent, false, nil
		}
		doc := ensureDocWithID(args.ID, args.Document)
		filter := b.resolveFilterWithDoc(args.Filter, doc)
		if len(filter) == 0 {
			return nil, args.Operation, true, false, errors.New("upsert/update operation requires _id or explicit filter")
		}
		wm := mongo.NewReplaceOneModel().
			SetFilter(filter).
			SetReplacement(doc).
			SetUpsert(true)
		return wm, args.Operation, true, false, nil

	case mongodb.Insert:
		doc := ensureDocWithID(args.ID, args.Document)
		filter := b.resolveFilterWithDoc(args.Filter, doc)
		if len(filter) == 0 {
			return nil, mongodb.Insert, true, false, errors.New("insert operation requires _id or explicit filter")
		}
		wm := mongo.NewReplaceOneModel().
			SetFilter(filter).
			SetReplacement(doc).
			SetUpsert(true)
		return wm, mongodb.Insert, true, false, nil

	default:
		return nil, args.Operation, false, false, fmt.Errorf("unsupported mongodb operation: %q", args.Operation)
	}
}

func ensureDocWithID(id string, doc bson.M) bson.M {
	if doc == nil {
		if id == "" {
			return nil
		}
		return bson.M{"_id": id}
	}
	if _, ok := doc["_id"]; !ok && id != "" {
		cp := maps.Clone(doc)
		cp["_id"] = id
		return cp
	}
	return doc
}

func (b *Bulk) resolveFilter(args *mongodb.ExecArgs) bson.M {
	if len(args.Filter) > 0 {
		return args.Filter
	}
	doc := ensureDocWithID(args.ID, args.Document)
	return b.buildFilter(doc)
}

func (b *Bulk) resolveFilterWithDoc(explicitFilter, doc bson.M) bson.M {
	if len(explicitFilter) > 0 {
		return explicitFilter
	}
	return b.buildFilter(doc)
}

func (b *Bulk) buildFilter(document map[string]any) bson.M {
	if document == nil {
		return nil
	}
	filter := bson.M{}
	if id, ok := document["_id"]; ok && id != nil {
		filter["_id"] = id
	}
	for _, shardKey := range b.shardKeys {
		value := b.getNestedValue(document, shardKey)
		if value != nil {
			filter[shardKey] = value
		}
	}
	return filter
}

func (b *Bulk) getNestedValue(document map[string]any, path string) any {
	if document == nil || path == "" {
		return nil
	}
	parts := strings.Split(path, ".")
	var current any = document

	for _, part := range parts {
		switch m := current.(type) {
		case map[string]any:
			val, ok := m[part]
			if !ok {
				return nil
			}
			current = val
		case bson.M:
			val, ok := m[part]
			if !ok {
				return nil
			}
			current = val
		default:
			return nil
		}
	}

	return current
}

func (b *Bulk) canCoalesceOp(op preparedOp) bool {
	if b.sinkResponseHandler != nil || len(b.shardKeys) > 0 || op.orderingKey == "" {
		return false
	}
	if op.args == nil || op.args.WriteModel != nil || len(op.args.Filter) > 0 || op.args.Update != nil {
		return false
	}
	switch op.args.Operation {
	case mongodb.Insert, mongodb.Update, mongodb.Upsert, mongodb.Delete:
		return true
	default:
		return false
	}
}

// coalesceBatch collapses repeated full-document upserts/deletes targeting the exact same (collection, _id)
// within a single batch when SinkResponseHandler and shardKeys are unused, preserving last-write-wins semantics.
func (b *Bulk) coalesceBatch(items []preparedOp) []preparedOp {
	if len(items) <= 1 || b.sinkResponseHandler != nil || len(b.shardKeys) > 0 {
		return items
	}

	// Only coalesce a key if every occurrence of that key in the batch is eligible.
	ineligible := make(map[string]struct{})
	lastIdx := make(map[string]int, len(items))
	hasDup := false

	for i, op := range items {
		if !b.canCoalesceOp(op) {
			if op.orderingKey != "" {
				ineligible[op.orderingKey] = struct{}{}
			}
			continue
		}
		if _, prev := lastIdx[op.orderingKey]; prev {
			hasDup = true
		}
		lastIdx[op.orderingKey] = i
	}
	if !hasDup {
		return items
	}

	out := make([]preparedOp, 0, len(items))
	for i, op := range items {
		if op.orderingKey != "" {
			if _, blocked := ineligible[op.orderingKey]; !blocked && b.canCoalesceOp(op) {
				if lastIdx[op.orderingKey] != i {
					continue
				}
			}
		}
		out = append(out, op)
	}
	return out
}

// splitIntoWaves partitions items into sequential waves where every item inside a wave
// has a distinct non-empty orderingKey, preserving strict per-key and unkeyed barrier ordering.
func splitIntoWaves(items []preparedOp) [][]preparedOp {
	if len(items) == 0 {
		return nil
	}
	var waves [][]preparedOp
	curStart := 0
	seen := make(map[string]struct{}, min(len(items), 128))
	hasUnkeyed := false

	for i, op := range items {
		needBreak := false
		if op.orderingKey == "" {
			if i > curStart {
				needBreak = true
			}
		} else if hasUnkeyed {
			needBreak = true
		} else if _, dup := seen[op.orderingKey]; dup {
			needBreak = true
		}

		if needBreak {
			waves = append(waves, items[curStart:i])
			curStart = i
			clear(seen)
			hasUnkeyed = false
		}

		if op.orderingKey == "" {
			hasUnkeyed = true
		} else {
			seen[op.orderingKey] = struct{}{}
		}
	}

	if curStart < len(items) {
		waves = append(waves, items[curStart:])
	}
	return waves
}

type collectionChunk struct {
	collection string
	ops        []preparedOp
}

func (b *Bulk) executeBatch(items []preparedOp, byteSize int64, latestEventTime time.Time) error {
	if err := b.reqCtx.Err(); err != nil {
		return err
	}

	ctx, span := tracer.Start(b.reqCtx, "mongodb.flush", trace.WithAttributes(
		attribute.Int("mongodb.batch.items", len(items)),
		attribute.Int64("mongodb.batch.bytes", byteSize),
	))
	defer span.End()

	startedTime := time.Now()
	coalesced := b.coalesceBatch(items)
	waves := splitIntoWaves(coalesced)

	for _, wave := range waves {
		if err := ctx.Err(); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return err
		}
		if err := b.executeWave(ctx, wave); err != nil {
			b.recordFlushMetrics(startedTime, latestEventTime, len(items), byteSize, false)
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return err
		}
	}

	b.recordFlushMetrics(startedTime, latestEventTime, len(items), byteSize, true)
	return nil
}

func (b *Bulk) recordFlushMetrics(startedTime, latestEventTime time.Time, itemCount int, byteSize int64, ok bool) {
	dur := time.Since(startedTime)
	durMs := dur.Milliseconds()

	if b.metrics != nil {
		b.metrics.bulkRequestProcessLatencyMs.Store(durMs)
		b.metrics.bulkRequestSize.Store(int64(itemCount))
		b.metrics.bulkRequestByteSize.Store(byteSize)
		b.metrics.batchDuration.observe(dur.Seconds())
		b.metrics.batchSize.observe(float64(itemCount))
		b.metrics.batchBytes.observe(float64(byteSize))
		if ok {
			b.metrics.batchFlushesSuccess.Add(1)
		} else {
			b.metrics.batchFlushesError.Add(1)
		}
		if !latestEventTime.IsZero() {
			latMs := max(time.Since(latestEventTime).Milliseconds(), 0)
			b.metrics.processLatencyMs.Store(latMs)
			if b.metricsRecorder != nil {
				b.metricsRecorder.RecordProcessLatency(latMs)
			}
		}
	}
	if b.metricsRecorder != nil {
		b.metricsRecorder.RecordBulkRequestProcessLatency(durMs)
	}
}

func (b *Bulk) buildWaveChunks(wave []preparedOp) []collectionChunk {
	if len(wave) == 0 {
		return nil
	}

	// Fast path: check if all items target the same collection.
	firstColl := wave[0].collection
	singleColl := true
	for i := 1; i < len(wave); i++ {
		if wave[i].collection != firstColl {
			singleColl = false
			break
		}
	}

	maxOps := max(b.maxBulkWriteOps, 1)
	if singleColl {
		chunks := make([]collectionChunk, 0, (len(wave)+maxOps-1)/maxOps)
		for start := 0; start < len(wave); start += maxOps {
			end := min(start+maxOps, len(wave))
			chunks = append(chunks, collectionChunk{
				collection: firstColl,
				ops:        wave[start:end],
			})
		}
		return chunks
	}

	groups := make(map[string][]preparedOp, 4)
	order := make([]string, 0, 4)
	for _, op := range wave {
		if _, exists := groups[op.collection]; !exists {
			order = append(order, op.collection)
		}
		groups[op.collection] = append(groups[op.collection], op)
	}

	chunks := make([]collectionChunk, 0, len(order))
	for _, coll := range order {
		ops := groups[coll]
		for start := 0; start < len(ops); start += maxOps {
			end := min(start+maxOps, len(ops))
			chunks = append(chunks, collectionChunk{
				collection: coll,
				ops:        ops[start:end],
			})
		}
	}
	return chunks
}

func (b *Bulk) executeWave(ctx context.Context, wave []preparedOp) error {
	chunks := b.buildWaveChunks(wave)
	if len(chunks) == 0 {
		return nil
	}
	if len(chunks) == 1 {
		return b.executeChunkWithRetry(ctx, chunks[0].collection, chunks[0].ops)
	}

	waveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	concurrency := min(max(b.concurrentRequest, 1), len(chunks))
	sem := make(chan struct{}, concurrency)

	var (
		wg       sync.WaitGroup
		errMu    sync.Mutex
		firstErr error
	)

	for _, ch := range chunks {
		if waveCtx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(chunk collectionChunk) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := b.executeChunkWithRetry(waveCtx, chunk.collection, chunk.ops); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				errMu.Unlock()
			}
		}(ch)
	}

	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func allOpsIdempotent(ops []preparedOp) bool {
	for _, op := range ops {
		if !op.idempotent {
			return false
		}
	}
	return true
}

func (b *Bulk) executeChunkWithRetry(ctx context.Context, collectionName string, ops []preparedOp) error {
	if len(ops) == 0 {
		return nil
	}
	if b.writer == nil {
		return errors.New("mongodb writer is not initialized")
	}

	collWriter := b.writer.Collection(collectionName)
	pending := ops
	delay := b.minRetryDelay
	attempt := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		res, dur, err := b.runBulkWriteAttempt(ctx, collWriter, collectionName, pending)
		if b.metrics != nil {
			b.metrics.recordBulkWriteDuration(dur)
		}
		if err == nil {
			b.recordChunkSuccess(collectionName, pending, res)
			b.notifySuccess(collectionName, pending)
			return nil
		}

		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			return context.Canceled
		}

		var bwe mongo.BulkWriteException
		if errors.As(err, &bwe) {
			retryOps, retryErr := b.handleBulkWriteException(collectionName, pending, res, bwe, attempt)
			if retryErr != nil {
				return retryErr
			}
			if len(retryOps) == 0 {
				return nil
			}
			pending = retryOps
			attempt++
			if b.metrics != nil {
				b.metrics.retriedWritesTotal.Add(1)
			}
			if !sleepWithContext(ctx, jitteredBackoff(delay)) {
				return ctx.Err()
			}
			delay = min(delay*2, b.maxRetryDelay)
			continue
		}

		cls := classifyMongoError(err)
		if b.metrics != nil {
			b.metrics.recordErrorClass(cls)
		}

		if attempt < b.maxRetries && isRetryableMongoError(err, allOpsIdempotent(pending)) {
			attempt++
			if b.metrics != nil {
				b.metrics.retriedWritesTotal.Add(1)
			}
			logger.Log.Warn(
				"retrying transient mongodb bulk write error",
				"collection", collectionName,
				"attempt", attempt,
				"errorClass", cls,
				"error", config.SanitizeCredentialsInText(err.Error()),
			)
			if !sleepWithContext(ctx, jitteredBackoff(delay)) {
				return ctx.Err()
			}
			delay = min(delay*2, b.maxRetryDelay)
			continue
		}

		b.recordOpsError(collectionName, pending)
		sanitizedErr := fmt.Errorf("bulk write error for collection %s: %s",
			collectionName, config.SanitizeCredentialsInText(err.Error()))
		if b.sinkResponseHandler != nil {
			b.notifyError(collectionName, pending, sanitizedErr)
			return nil
		}
		return sanitizedErr
	}
}

func (b *Bulk) runBulkWriteAttempt(
	ctx context.Context,
	collWriter CollectionWriter,
	collectionName string,
	pending []preparedOp,
) (*mongo.BulkWriteResult, time.Duration, error) {
	writeModels := make([]mongo.WriteModel, len(pending))
	for i, op := range pending {
		writeModels[i] = op.writeModel
	}

	attemptCtx, span := tracer.Start(ctx, "mongodb.bulk_write", trace.WithAttributes(
		attribute.String("mongodb.collection", collectionName),
		attribute.Int("mongodb.operations", len(writeModels)),
		attribute.Bool("mongodb.ordered", b.ordered),
	))
	defer span.End()

	reqCtx, cancel := context.WithTimeout(attemptCtx, b.bulkRequestTimeout)
	defer cancel()

	if b.metrics != nil {
		b.metrics.inFlightRequests.Add(1)
		defer b.metrics.inFlightRequests.Add(-1)
	}

	start := time.Now()
	res, err := collWriter.BulkWrite(reqCtx, writeModels, options.BulkWrite().SetOrdered(b.ordered))
	dur := time.Since(start)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, config.SanitizeCredentialsInText(err.Error()))
	}
	return res, dur, err
}

type bulkWritePartition struct {
	succeeded []preparedOp
	retryable []preparedOp
	permanent []preparedOp
	permErrs  []error
}

// handleBulkWriteException classifies per-document write errors and write concern errors.
// It returns a slice of retryable ops if another attempt should be made, or an error if fatal.
func (b *Bulk) handleBulkWriteException(
	collectionName string,
	pending []preparedOp,
	res *mongo.BulkWriteResult,
	bwe mongo.BulkWriteException,
	attempt int,
) ([]preparedOp, error) {
	if len(bwe.WriteErrors) == 0 && bwe.WriteConcernError != nil {
		return b.handleWriteConcernOnlyException(collectionName, pending, bwe, attempt)
	}

	part := b.partitionBulkWriteErrors(collectionName, pending, bwe.WriteErrors, attempt)
	b.applyWriteConcernToSucceeded(collectionName, &part, res, bwe.WriteConcernError, attempt)

	if len(part.permanent) > 0 {
		if err := b.dispatchPermanentErrors(collectionName, part.permanent, part.permErrs); err != nil {
			return nil, err
		}
	}
	return part.retryable, nil
}

func (b *Bulk) handleWriteConcernOnlyException(
	collectionName string,
	pending []preparedOp,
	bwe mongo.BulkWriteException,
	attempt int,
) ([]preparedOp, error) {
	cls := classifyMongoError(bwe)
	if b.metrics != nil {
		b.metrics.recordErrorClass(cls)
	}
	if attempt < b.maxRetries && isRetryableWriteConcernError(bwe.WriteConcernError, allOpsIdempotent(pending)) {
		return pending, nil
	}
	b.recordOpsError(collectionName, pending)
	err := fmt.Errorf("bulk write concern error for collection %s: %s",
		collectionName, config.SanitizeCredentialsInText(bwe.Error()))
	if b.sinkResponseHandler != nil {
		b.notifyError(collectionName, pending, err)
		return nil, nil
	}
	return nil, err
}

func (b *Bulk) partitionBulkWriteErrors(
	collectionName string,
	pending []preparedOp,
	writeErrors []mongo.BulkWriteError,
	attempt int,
) bulkWritePartition {
	errByIdx := make(map[int]mongo.BulkWriteError, len(writeErrors))
	firstErrIdx := len(pending)
	for _, we := range writeErrors {
		if we.Index >= 0 && we.Index < len(pending) {
			if _, exists := errByIdx[we.Index]; !exists {
				errByIdx[we.Index] = we
			}
			firstErrIdx = min(firstErrIdx, we.Index)
		}
	}

	firstOrderedErrRetryable := b.ordered && firstErrIdx < len(pending) &&
		attempt < b.maxRetries && isRetryableWriteError(errByIdx[firstErrIdx], pending[firstErrIdx].idempotent)

	var part bulkWritePartition
	for i, op := range pending {
		we, failed := errByIdx[i]
		if !failed {
			if !b.ordered || i <= firstErrIdx {
				part.succeeded = append(part.succeeded, op)
				continue
			}
			if firstOrderedErrRetryable {
				part.retryable = append(part.retryable, op)
			} else {
				part.permanent = append(part.permanent, op)
				part.permErrs = append(part.permErrs, fmt.Errorf("skipped after ordered bulk write error at index %d: %s",
					firstErrIdx, config.SanitizeCredentialsInText(errByIdx[firstErrIdx].Message)))
			}
			continue
		}

		cls := classifyMongoErrorCode(we.Code)
		if cls == "" {
			cls = errClassOther
		}
		if b.metrics != nil {
			b.metrics.recordErrorClass(cls)
		}
		if attempt < b.maxRetries && isRetryableWriteError(we, op.idempotent) {
			part.retryable = append(part.retryable, op)
			continue
		}
		part.permanent = append(part.permanent, op)
		part.permErrs = append(part.permErrs, fmt.Errorf("bulk write error (code %d) for collection %s: %s",
			we.Code, collectionName, config.SanitizeCredentialsInText(we.Message)))
	}
	return part
}

func (b *Bulk) applyWriteConcernToSucceeded(
	collectionName string,
	part *bulkWritePartition,
	res *mongo.BulkWriteResult,
	wce *mongo.WriteConcernError,
	attempt int,
) {
	if len(part.succeeded) == 0 {
		return
	}
	if wce == nil {
		b.recordChunkSuccess(collectionName, part.succeeded, res)
		b.notifySuccess(collectionName, part.succeeded)
		return
	}
	cls := classifyMongoErrorCode(wce.Code)
	if cls == "" {
		cls = errClassWriteConcern
	}
	if b.metrics != nil {
		b.metrics.recordErrorClass(cls)
	}
	if attempt < b.maxRetries && isRetryableWriteConcernError(wce, allOpsIdempotent(part.succeeded)) {
		part.retryable = append(part.retryable, part.succeeded...)
		return
	}
	wceErr := fmt.Errorf("bulk write concern error for collection %s: %s",
		collectionName, config.SanitizeCredentialsInText(wce.Message))
	for _, op := range part.succeeded {
		part.permanent = append(part.permanent, op)
		part.permErrs = append(part.permErrs, wceErr)
	}
}

func (b *Bulk) dispatchPermanentErrors(collectionName string, permOps []preparedOp, permErrs []error) error {
	b.recordOpsError(collectionName, permOps)
	if b.sinkResponseHandler == nil {
		return permErrs[0]
	}
	for i, op := range permOps {
		if b.metrics != nil {
			b.metrics.sinkHandlerErrorsTotal.Add(1)
		}
		b.sinkResponseHandler.OnError(&SinkResponseContext{
			Collection: collectionName,
			Model:      op.model,
			WriteModel: op.writeModel,
			Operation:  op.opType,
			Err:        permErrs[i],
		})
	}
	return nil
}

func (b *Bulk) recordChunkSuccess(collectionName string, ops []preparedOp, res *mongo.BulkWriteResult) {
	if b.metrics == nil && b.metricsRecorder == nil {
		return
	}

	var updateOpsCount, deleteOpsCount int64
	for _, op := range ops {
		if b.metrics != nil {
			b.metrics.recordWriteOps(collectionName, string(op.opType), statusSuccess, 1)
		}
		if op.isDelete {
			deleteOpsCount++
		} else {
			updateOpsCount++
		}
	}

	legacyUpdates := updateOpsCount
	legacyDeletes := deleteOpsCount
	if res != nil {
		// In MongoDB BulkWriteResult, MatchedCount includes ModifiedCount and is disjoint from UpsertedCount and InsertedCount.
		resUpdates := res.InsertedCount + res.MatchedCount + res.UpsertedCount
		if resUpdates > 0 {
			legacyUpdates = resUpdates
		}
		if res.DeletedCount > 0 || deleteOpsCount == 0 {
			legacyDeletes = res.DeletedCount
		}
	}

	if b.metrics != nil {
		b.metrics.recordLegacyUpdate(collectionName, statusSuccess, legacyUpdates)
		b.metrics.recordLegacyDelete(collectionName, statusSuccess, legacyDeletes)
	}
	if b.metricsRecorder != nil {
		if legacyUpdates > 0 {
			b.metricsRecorder.RecordUpdateSuccess(collectionName, legacyUpdates)
		}
		if legacyDeletes > 0 {
			b.metricsRecorder.RecordDeleteSuccess(collectionName, legacyDeletes)
		}
	}
}

func (b *Bulk) recordOpsError(collectionName string, ops []preparedOp) {
	var updateErrs, deleteErrs int64
	for _, op := range ops {
		if b.metrics != nil {
			b.metrics.recordWriteOps(collectionName, string(op.opType), statusError, 1)
		}
		if op.isDelete {
			deleteErrs++
		} else {
			updateErrs++
		}
	}
	if b.metrics != nil {
		b.metrics.recordLegacyUpdate(collectionName, statusError, updateErrs)
		b.metrics.recordLegacyDelete(collectionName, statusError, deleteErrs)
	}
	if b.metricsRecorder != nil {
		if updateErrs > 0 {
			b.metricsRecorder.RecordUpdateError(collectionName, updateErrs)
		}
		if deleteErrs > 0 {
			b.metricsRecorder.RecordDeleteError(collectionName, deleteErrs)
		}
	}
}

func (b *Bulk) notifySuccess(collectionName string, ops []preparedOp) {
	if b.sinkResponseHandler == nil {
		return
	}
	for _, op := range ops {
		b.sinkResponseHandler.OnSuccess(&SinkResponseContext{
			Collection: collectionName,
			Model:      op.model,
			WriteModel: op.writeModel,
			Operation:  op.opType,
		})
	}
}

func (b *Bulk) notifyError(collectionName string, ops []preparedOp, err error) {
	if b.sinkResponseHandler == nil {
		return
	}
	for _, op := range ops {
		if b.metrics != nil {
			b.metrics.sinkHandlerErrorsTotal.Add(1)
		}
		b.sinkResponseHandler.OnError(&SinkResponseContext{
			Collection: collectionName,
			Model:      op.model,
			WriteModel: op.writeModel,
			Operation:  op.opType,
			Err:        err,
		})
	}
}

func estimateExecArgsSize(args *mongodb.ExecArgs) int64 {
	if args == nil {
		return 0
	}
	size := int64(len(args.ID) + len(args.MongoCollection) + len(args.Operation) + 32)
	size += estimateValueSize(args.Document, 0)
	size += estimateValueSize(args.Filter, 0)
	size += estimateValueSize(args.Update, 0)
	return size
}

func estimateValueSize(v any, depth int) int64 {
	if v == nil || depth >= maxByteEstimateRecursionDepth {
		return 8
	}
	switch x := v.(type) {
	case string:
		return int64(len(x)) + 8
	case []byte:
		return int64(len(x)) + 8
	case bson.M:
		var total int64 = 16
		for k, val := range x {
			total += int64(len(k)) + estimateValueSize(val, depth+1)
		}
		return total
	case map[string]any:
		var total int64 = 16
		for k, val := range x {
			total += int64(len(k)) + estimateValueSize(val, depth+1)
		}
		return total
	case bson.A:
		var total int64 = 16
		for _, elem := range x {
			total += estimateValueSize(elem, depth+1)
		}
		return total
	case []any:
		var total int64 = 16
		for _, elem := range x {
			total += estimateValueSize(elem, depth+1)
		}
		return total
	default:
		return 16
	}
}
