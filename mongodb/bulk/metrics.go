package bulk

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxWriteMetricKeys = 1000
	otherMetricLabel   = "__other__"
)

var (
	// DurationHistogramBuckets defines Prometheus latency buckets in seconds for MongoDB batches and bulk writes.
	DurationHistogramBuckets = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	// BatchSizeHistogramBuckets defines Prometheus buckets for MongoDB batch item counts.
	BatchSizeHistogramBuckets = []float64{1, 10, 50, 100, 250, 500, 1000, 2000, 5000, 10000}
	// BatchBytesHistogramBuckets defines Prometheus buckets for estimated MongoDB batch byte sizes.
	BatchBytesHistogramBuckets = []float64{1024, 4096, 16384, 65536, 262144, 1048576, 4194304, 16777216, 67108864}
)

// HistogramSnapshot holds an immutable point-in-time snapshot of a fixed-bucket histogram.
type HistogramSnapshot struct {
	Buckets map[float64]uint64
	Sum     float64
	Count   uint64
}

type fixedHistogram struct {
	bounds []float64
	counts []atomic.Uint64
	sum    atomic.Uint64 // math.Float64bits
	count  atomic.Uint64
	sumMu  sync.Mutex
}

func newFixedHistogram(bounds []float64) fixedHistogram {
	return fixedHistogram{
		bounds: bounds,
		counts: make([]atomic.Uint64, len(bounds)),
	}
}

func (h *fixedHistogram) observe(v float64) {
	if math.IsNaN(v) || v < 0 {
		v = 0
	}
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i].Add(1)
		}
	}
	h.count.Add(1)
	h.sumMu.Lock()
	cur := math.Float64frombits(h.sum.Load())
	h.sum.Store(math.Float64bits(cur + v))
	h.sumMu.Unlock()
}

func (h *fixedHistogram) snapshot() HistogramSnapshot {
	buckets := make(map[float64]uint64, len(h.bounds))
	for i, b := range h.bounds {
		buckets[b] = h.counts[i].Load()
	}
	return HistogramSnapshot{
		Buckets: buckets,
		Count:   h.count.Load(),
		Sum:     math.Float64frombits(h.sum.Load()),
	}
}

func emptyHistogramSnapshot(bounds []float64) HistogramSnapshot {
	buckets := make(map[float64]uint64, len(bounds))
	for _, b := range bounds {
		buckets[b] = 0
	}
	return HistogramSnapshot{Buckets: buckets}
}

// LegacyOpMetricKey identifies a legacy (collection, status) counter series.
type LegacyOpMetricKey struct {
	Collection string
	Status     string
}

// WriteMetricKey identifies a (collection, operation, status) counter series.
type WriteMetricKey struct {
	Collection string
	Operation  string
	Status     string
}

// MetricsSnapshot is an immutable snapshot of all MongoDB connector metrics.
type MetricsSnapshot struct {
	ProcessLatencyMs            int64
	BulkRequestProcessLatencyMs int64
	BulkRequestSize             int64
	BulkRequestByteSize         int64

	UpdateOpsByCollectionStatus map[LegacyOpMetricKey]uint64
	DeleteOpsByCollectionStatus map[LegacyOpMetricKey]uint64

	BatchFlushesSuccess uint64
	BatchFlushesError   uint64

	BatchDuration     HistogramSnapshot
	BatchSize         HistogramSnapshot
	BatchBytes        HistogramSnapshot
	BulkWriteDuration HistogramSnapshot
	MapperDuration    HistogramSnapshot

	WritesByCollectionOp map[WriteMetricKey]uint64

	RetriedWritesTotal     uint64
	WriteErrorsByClass     map[string]uint64
	SkippedEventsTotal     uint64
	InFlightBatches        int64
	InFlightRequests       int64
	PendingAcks            int64
	SlotWaitsTotal         uint64
	KeyConflictWaitsTotal  uint64
	SinkHandlerErrorsTotal uint64
}

type bulkMetrics struct {
	batchDuration     fixedHistogram
	batchSize         fixedHistogram
	batchBytes        fixedHistogram
	bulkWriteDuration fixedHistogram
	mapperDuration    fixedHistogram

	processLatencyMs            atomic.Int64
	bulkRequestProcessLatencyMs atomic.Int64
	bulkRequestSize             atomic.Int64
	bulkRequestByteSize         atomic.Int64

	batchFlushesSuccess    atomic.Uint64
	batchFlushesError      atomic.Uint64
	retriedWritesTotal     atomic.Uint64
	skippedEventsTotal     atomic.Uint64
	inFlightRequests       atomic.Int64
	sinkHandlerErrorsTotal atomic.Uint64

	errTimeout       atomic.Uint64
	errNetwork       atomic.Uint64
	errPrimaryChange atomic.Uint64
	errDuplicateKey  atomic.Uint64
	errWriteConcern  atomic.Uint64
	errValidation    atomic.Uint64
	errAuth          atomic.Uint64
	errOther         atomic.Uint64

	writesMu          sync.Mutex
	writesByKey       map[WriteMetricKey]uint64
	distinctWriteKeys map[string]struct{}
	updateOps         map[LegacyOpMetricKey]uint64
	deleteOps         map[LegacyOpMetricKey]uint64
	distinctColls     map[string]struct{}
}

func newBulkMetrics() *bulkMetrics {
	return &bulkMetrics{
		batchDuration:     newFixedHistogram(DurationHistogramBuckets),
		batchSize:         newFixedHistogram(BatchSizeHistogramBuckets),
		batchBytes:        newFixedHistogram(BatchBytesHistogramBuckets),
		bulkWriteDuration: newFixedHistogram(DurationHistogramBuckets),
		mapperDuration:    newFixedHistogram(DurationHistogramBuckets),
		writesByKey:       make(map[WriteMetricKey]uint64, 16),
		distinctWriteKeys: make(map[string]struct{}, 16),
		updateOps:         make(map[LegacyOpMetricKey]uint64, 16),
		deleteOps:         make(map[LegacyOpMetricKey]uint64, 16),
		distinctColls:     make(map[string]struct{}, 16),
	}
}

func (m *bulkMetrics) normalizeCollectionLocked(collection string) string {
	if collection == "" {
		collection = "_unknown"
	}
	if _, ok := m.distinctColls[collection]; !ok {
		if len(m.distinctColls) >= maxWriteMetricKeys {
			return otherMetricLabel
		}
		m.distinctColls[collection] = struct{}{}
	}
	return collection
}

func (m *bulkMetrics) recordLegacyUpdate(collection, status string, count int64) {
	if m == nil || count <= 0 {
		return
	}
	m.writesMu.Lock()
	coll := m.normalizeCollectionLocked(collection)
	m.updateOps[LegacyOpMetricKey{Collection: coll, Status: status}] += uint64(count)
	m.writesMu.Unlock()
}

func (m *bulkMetrics) recordLegacyDelete(collection, status string, count int64) {
	if m == nil || count <= 0 {
		return
	}
	m.writesMu.Lock()
	coll := m.normalizeCollectionLocked(collection)
	m.deleteOps[LegacyOpMetricKey{Collection: coll, Status: status}] += uint64(count)
	m.writesMu.Unlock()
}

func (m *bulkMetrics) recordWriteOps(collection, op, status string, count uint64) {
	if m == nil || count == 0 {
		return
	}
	if collection == "" {
		collection = "_unknown"
	}
	if op == "" {
		op = "raw"
	}
	pair := collection + "\x00" + op

	m.writesMu.Lock()
	if _, ok := m.distinctWriteKeys[pair]; !ok {
		if len(m.distinctWriteKeys) >= maxWriteMetricKeys {
			collection = otherMetricLabel
			op = otherMetricLabel
		} else {
			m.distinctWriteKeys[pair] = struct{}{}
		}
	}
	key := WriteMetricKey{Collection: collection, Operation: op, Status: status}
	m.writesByKey[key] += count
	m.writesMu.Unlock()
}

func (m *bulkMetrics) recordBulkWriteDuration(dur time.Duration) {
	if m == nil {
		return
	}
	m.bulkWriteDuration.observe(dur.Seconds())
}

func (m *bulkMetrics) recordErrorClass(class string) {
	if m == nil {
		return
	}
	switch class {
	case errClassTimeout:
		m.errTimeout.Add(1)
	case errClassNetwork:
		m.errNetwork.Add(1)
	case errClassPrimaryChange:
		m.errPrimaryChange.Add(1)
	case errClassDuplicateKey:
		m.errDuplicateKey.Add(1)
	case errClassWriteConcern:
		m.errWriteConcern.Add(1)
	case errClassValidation:
		m.errValidation.Add(1)
	case errClassAuth:
		m.errAuth.Add(1)
	default:
		m.errOther.Add(1)
	}
}

func (m *bulkMetrics) snapshotMaps() (
	map[WriteMetricKey]uint64,
	map[LegacyOpMetricKey]uint64,
	map[LegacyOpMetricKey]uint64,
) {
	m.writesMu.Lock()
	defer m.writesMu.Unlock()

	writes := make(map[WriteMetricKey]uint64, len(m.writesByKey))
	for k, v := range m.writesByKey {
		writes[k] = v
	}
	updates := make(map[LegacyOpMetricKey]uint64, len(m.updateOps))
	for k, v := range m.updateOps {
		updates[k] = v
	}
	deletes := make(map[LegacyOpMetricKey]uint64, len(m.deleteOps))
	for k, v := range m.deleteOps {
		deletes[k] = v
	}
	return writes, updates, deletes
}
