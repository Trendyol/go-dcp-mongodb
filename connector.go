package dcpmongodb

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	godcp "github.com/Trendyol/go-dcp"
	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/couchbase"
	"github.com/Trendyol/go-dcp-mongodb/metric"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp-mongodb/mongodb/bulk"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	dcpCouchbase "github.com/Trendyol/go-dcp/couchbase"
	"github.com/Trendyol/go-dcp/logger"
	md "github.com/Trendyol/go-dcp/metadata"
	"github.com/Trendyol/go-dcp/models"
	"github.com/prometheus/client_golang/prometheus"
	"go.mongodb.org/mongo-driver/mongo"
	yamlv3 "gopkg.in/yaml.v3"
)

const defaultConnectorShutdownDrainTimeout = 15 * time.Second

var envPlaceholderPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Connector controls the lifecycle of a Couchbase DCP-to-MongoDB connector.
type Connector interface {
	Start()
	Close()
	GetDcpClient() any
	GetBulk() *bulk.Bulk
	GetMongoClient() *mongo.Client
}

type shutdownHookCollector struct {
	prometheus.Collector
	onClose func()
}

func (s *shutdownHookCollector) Close() {
	if s != nil && s.onClose != nil {
		s.onClose()
	}
}

type connector struct {
	dcp                  godcp.Dcp
	bulk                 *bulk.Bulk
	mapper               Mapper
	batchMapper          BatchMapper
	config               *config.Config
	stateMu              sync.Mutex
	shutdownDrainTimeout time.Duration
	drainTimerMu         sync.Mutex
	drainTimer           *time.Timer
	drainTimerOnce       sync.Once
	drainTimerStopped    bool
	closeOnce            sync.Once
	shuttingDown         atomic.Bool
	explicitClose        atomic.Bool
	drainTimedOut        atomic.Bool
	started              bool
	closing              bool
}

func (c *connector) isFiniteMode() bool {
	return c != nil && c.config != nil && c.config.Dcp.Dcp.Mode == dcpConfig.DcpModeFinite
}

func (c *connector) Start() {
	if c == nil || c.dcp == nil {
		return
	}
	c.stateMu.Lock()
	if c.started || c.closing {
		c.stateMu.Unlock()
		return
	}
	c.started = true
	c.stateMu.Unlock()

	startReturned := false
	defer func() {
		c.markClosing()
		var fatal any
		if c.bulk != nil {
			c.bulk.MarkShuttingDown()
			c.bulk.Close()
			fatal = c.bulk.TakeFatalErr()
		}
		c.stopShutdownDrainTimer()
		if startReturned && fatal != nil {
			panic(fatal)
		}
		if startReturned && c.isFiniteMode() && !c.explicitClose.Load() && c.drainTimedOut.Load() {
			panic(errors.New("finite mode shutdown drain timed out before final MongoDB writes completed"))
		}
	}()
	c.dcp.Start()
	startReturned = true
}

func (c *connector) armShutdownDrainTimer() {
	c.drainTimerOnce.Do(func() {
		drainTimeout := c.shutdownDrainTimeout
		if drainTimeout <= 0 {
			drainTimeout = defaultConnectorShutdownDrainTimeout
		}
		if c.isFiniteMode() && !c.explicitClose.Load() &&
			(c.shutdownDrainTimeout <= 0 || c.shutdownDrainTimeout == defaultConnectorShutdownDrainTimeout) &&
			c.config.MongoDB.Timeouts.BulkRequestTimeoutMS > 0 {
			bulkTimeout := time.Duration(c.config.MongoDB.Timeouts.BulkRequestTimeoutMS) * time.Millisecond
			drainTimeout = max(drainTimeout, bulkTimeout+5*time.Second)
		}
		timer := time.AfterFunc(drainTimeout, func() {
			c.drainTimedOut.Store(true)
			if c.bulk != nil {
				c.bulk.Cancel()
			}
		})
		c.drainTimerMu.Lock()
		stopped := c.drainTimerStopped
		if !stopped {
			c.drainTimer = timer
		}
		c.drainTimerMu.Unlock()
		if stopped {
			timer.Stop()
		}
	})
}

func (c *connector) stopShutdownDrainTimer() {
	c.drainTimerMu.Lock()
	c.drainTimerStopped = true
	timer := c.drainTimer
	c.drainTimer = nil
	c.drainTimerMu.Unlock()
	if timer != nil {
		timer.Stop()
	}
}

func (c *connector) markClosing() {
	c.stateMu.Lock()
	c.closing = true
	c.stateMu.Unlock()
}

func (c *connector) beginShutdown() {
	c.shuttingDown.Store(true)
	c.markClosing()
	if c.bulk != nil {
		c.bulk.MarkShuttingDown()
	}
	c.armShutdownDrainTimer()
}

func (c *connector) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.explicitClose.Store(true)
		if c.bulk != nil {
			c.bulk.MarkExplicitClose()
		}
		c.beginShutdown()
		defer c.stopShutdownDrainTimer()

		if c.dcp != nil {
			c.dcp.Close()
		}
		if c.bulk != nil {
			c.bulk.Close()
		}
	})
}

func (c *connector) GetDcpClient() any {
	if c == nil || c.dcp == nil {
		return nil
	}
	return c.dcp.GetClient()
}

func (c *connector) GetBulk() *bulk.Bulk {
	if c == nil {
		return nil
	}
	return c.bulk
}

func (c *connector) GetMongoClient() *mongo.Client {
	if c == nil || c.bulk == nil {
		return nil
	}
	return c.bulk.GetMongoClient()
}

func batchItemToEvent(item *models.BatchItem) (couchbase.Event, bool) {
	params := couchbase.EventParams{
		ScopeName:      item.ScopeName,
		CollectionName: item.CollectionName,
		EventTime:      item.EventTime,
		Key:            item.Key,
		Value:          item.Value,
		Cas:            item.Cas,
		SeqNo:          item.Offset.SeqNo,
		RevNo:          item.RevNo,
		VbUuid:         item.Offset.VbUUID,
		VbID:           item.VbID,
	}
	switch item.Kind {
	case models.BatchEventMutation:
		return couchbase.NewMutateEventWithParams(params), true
	case models.BatchEventExpiration:
		return couchbase.NewExpireEventWithParams(params), true
	case models.BatchEventDeletion:
		return couchbase.NewDeleteEventWithParams(params), true
	default:
		return couchbase.Event{}, false
	}
}

func (c *connector) mapBatchItem(item *models.BatchItem) (time.Time, string, string, []mongodb.Model) {
	ev, ok := batchItemToEvent(item)
	if !ok {
		return item.EventTime, item.ScopeName, item.CollectionName, nil
	}
	return item.EventTime, item.ScopeName, item.CollectionName, c.mapper(ev)
}

func (c *connector) handleBatch(batch *models.Batch) error {
	if batch == nil || len(batch.Items) == 0 || c.bulk.IsClosed() {
		return nil
	}
	origItems := batch.Items
	var skipped uint64

	if c.batchMapper != nil {
		view := &models.Batch{
			Items: slices.Clone(origItems),
			Bytes: batch.Bytes,
		}
		mapStart := time.Now()
		var mapDur time.Duration
		mapRecorded := false
		defer func() {
			if !mapRecorded {
				mapDur = time.Since(mapStart)
			}
			c.bulk.RecordMapperDuration(mapDur)
			c.bulk.RecordSkippedEvents(skipped)
		}()
		mapped := c.batchMapper(view)
		mapDur = time.Since(mapStart)
		mapRecorded = true
		if len(mapped) > len(origItems) {
			logger.Log.Warn(
				"batch mapper returned more entries than batch items; ignoring trailing entries",
				"mapped", len(mapped),
				"items", len(origItems),
			)
		}
		c.bulk.ProcessBatch(
			len(origItems),
			func(i int) (time.Time, string, string, []mongodb.Model) {
				item := &origItems[i]
				if i >= len(mapped) || len(mapped[i]) == 0 {
					skipped++
					return item.EventTime, item.ScopeName, item.CollectionName, nil
				}
				return item.EventTime, item.ScopeName, item.CollectionName, mapped[i]
			},
			batch.Ack,
			batch.Commit,
		)
		return nil
	}

	var mapDur time.Duration
	var mappedCount uint64
	defer func() {
		if mappedCount > 0 {
			c.bulk.RecordSkippedEvents(skipped)
			c.bulk.RecordMapperDuration(mapDur)
		}
	}()
	c.bulk.ProcessBatch(
		len(origItems),
		func(i int) (time.Time, string, string, []mongodb.Model) {
			item := &origItems[i]
			mappedCount++
			start := time.Now()
			evTime, scopeName, collName, actions := c.mapBatchItem(item)
			mapDur += time.Since(start)
			if len(actions) == 0 {
				skipped++
			}
			return evTime, scopeName, collName, actions
		},
		batch.Ack,
		batch.Commit,
	)
	return nil
}

func isYAMLNullLiteral(s string) bool {
	switch s {
	case "", "~", "null", "Null", "NULL":
		return true
	default:
		return false
	}
}

func expandYAMLEnvNodes(node *yamlv3.Node) {
	if node == nil {
		return
	}
	if node.Kind == yamlv3.ScalarNode && (node.Tag == "!!str" || node.Tag == "") && strings.Contains(node.Value, "${") {
		replaced := false
		out := envPlaceholderPattern.ReplaceAllStringFunc(node.Value, func(match string) string {
			name := match[2 : len(match)-1]
			val, ok := os.LookupEnv(name)
			if !ok {
				return match
			}
			replaced = true
			return val
		})
		if replaced {
			node.Value = out
			if node.Style == 0 && !isYAMLNullLiteral(out) {
				node.Tag = ""
			} else if node.Style != 0 {
				node.Tag = "!!str"
			}
		}
	}
	for _, child := range node.Content {
		expandYAMLEnvNodes(child)
	}
}

func newConnectorConfigFromPath(path string) (*config.Config, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc yamlv3.Node
	if err := yamlv3.Unmarshal(file, &doc); err != nil {
		return nil, err
	}
	expandYAMLEnvNodes(&doc)
	var c config.Config
	if doc.Kind != 0 {
		if err := doc.Decode(&c); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func newConfig(cf any) (*config.Config, error) {
	switch v := cf.(type) {
	case *config.Config:
		if v == nil {
			return nil, errors.New("config cannot be nil")
		}
		return v.Clone(), nil
	case config.Config:
		return v.Clone(), nil
	case string:
		return newConnectorConfigFromPath(v)
	default:
		return nil, errors.New("invalid config")
	}
}

type connectorOptions struct {
	mapper              Mapper
	batchMapper         BatchMapper
	sinkResponseHandler bulk.SinkResponseHandler
	mongoClient         *mongo.Client
	databaseWriter      bulk.DatabaseWriter
	md                  md.Metadata
	mdFunc              func(client dcpCouchbase.Client) md.Metadata
	customLogger        *slog.Logger
	metricCollectors    []prometheus.Collector
	mapperSet           bool
	loggerSet           bool
	newDcpClientFn      func(*dcpConfig.Dcp, *config.Config, int, *connector, connectorOptions) (godcp.Dcp, error)
}

func newDcpClient(
	dcpCfg *dcpConfig.Dcp,
	cfg *config.Config,
	byteSizeLimit int,
	conn *connector,
	opts connectorOptions,
) (godcp.Dcp, error) {
	batchCfg := models.BatchConfig{
		MaxEvents:     cfg.MongoDB.Batch.MessageCountLimit,
		MaxBytes:      byteSizeLimit,
		FlushInterval: cfg.MongoDB.Batch.TickerDuration,
		AutoAck:       false,
	}
	if opts.loggerSet {
		return godcp.NewBatchDcpWithLogger(dcpCfg, batchCfg, conn.handleBatch, opts.customLogger)
	}
	return godcp.NewBatchDcp(dcpCfg, batchCfg, conn.handleBatch)
}

func isBuiltinDcpMetadataType(metadataType string) bool {
	switch metadataType {
	case "", dcpConfig.MetadataTypeCouchbase, dcpConfig.MetadataTypeFile, dcpConfig.MetadataTypeNoop:
		return true
	default:
		return false
	}
}

func prepareConnectorConfig(cf any, opts connectorOptions) (*config.Config, int, error) {
	cfg, err := newConfig(cf)
	if err != nil {
		return nil, 0, err
	}
	if opts.mapperSet && opts.mapper == nil && opts.batchMapper == nil {
		return nil, 0, errors.New("mapper cannot be nil")
	}
	cpType, err := config.NormalizeCheckpointType(cfg.Dcp.Checkpoint.Type)
	if err != nil {
		return nil, 0, err
	}
	cfg.ApplyDefaults()
	cfg.Dcp.Checkpoint.Type = cpType

	if opts.mongoClient == nil && opts.databaseWriter == nil {
		if err := cfg.Validate(); err != nil {
			return nil, 0, err
		}
	} else if err := cfg.MongoDB.ValidateRuntime(); err != nil {
		return nil, 0, err
	}

	byteSizeLimit, err := cfg.MongoDB.Batch.ParseByteSizeLimit()
	if err != nil {
		return nil, 0, err
	}

	return cfg, byteSizeLimit, nil
}

func attachConnectorMetadata(dcpClient godcp.Dcp, opts connectorOptions) error {
	switch {
	case opts.md != nil:
		dcpClient.SetMetadata(opts.md)
	case opts.mdFunc != nil:
		custom := opts.mdFunc(dcpClient.GetClient())
		if custom == nil {
			return errors.New("metadata func returned nil")
		}
		dcpClient.SetMetadata(custom)
	}
	return nil
}

func newConnector(cf any, opts connectorOptions) (Connector, error) {
	cfg, byteSizeLimit, err := prepareConnectorConfig(cf, opts)
	if err != nil {
		return nil, err
	}

	metadataType := strings.TrimSpace(cfg.Dcp.Metadata.Type)
	if opts.md == nil && opts.mdFunc == nil && !isBuiltinDcpMetadataType(metadataType) {
		return nil, errors.New("unsupported metadata type: " + metadataType)
	}

	if opts.loggerSet {
		logger.Set(opts.customLogger)
	}
	printConfiguration(cfg.MongoDB)

	conn := &connector{
		config:               cfg,
		mapper:               opts.mapper,
		batchMapper:          opts.batchMapper,
		shutdownDrainTimeout: defaultConnectorShutdownDrainTimeout,
	}
	if !opts.mapperSet && conn.batchMapper == nil {
		if cfg.MongoDB.Batch.ConcurrentRequest > 1 {
			conn.batchMapper = newParallelDefaultBatchMapper(cfg.MongoDB.Batch.ConcurrentRequest)
		} else {
			conn.mapper = DefaultMapper
		}
	} else if conn.mapper == nil && conn.batchMapper == nil {
		conn.mapper = DefaultMapper
	}

	dcpCfg := cfg.Dcp
	if opts.md != nil || opts.mdFunc != nil {
		dcpCfg.Metadata.Type = dcpConfig.MetadataTypeNoop
	}

	dcpFactory := opts.newDcpClientFn
	if dcpFactory == nil {
		dcpFactory = newDcpClient
	}
	dcpClient, err := dcpFactory(&dcpCfg, cfg, byteSizeLimit, conn, opts)
	if err != nil {
		logger.Log.Error("Dcp error", "error", config.SanitizeCredentialsInText(err.Error()))
		return nil, err
	}
	conn.dcp = dcpClient

	cleanupDcp := func() {
		if dcpClient != nil {
			dcpClient.Close()
		}
	}

	if err := attachConnectorMetadata(dcpClient, opts); err != nil {
		cleanupDcp()
		return nil, err
	}

	bulkProcessor, err := bulk.NewBulkWithOptions(cfg, func() { dcpClient.Commit() }, bulk.Options{
		Client:              opts.mongoClient,
		DatabaseWriter:      opts.databaseWriter,
		SinkResponseHandler: opts.sinkResponseHandler,
	})
	if err != nil {
		cleanupDcp()
		return nil, err
	}
	conn.bulk = bulkProcessor

	dcpClient.SetEventHandler(&DcpEventHandler{
		isFinite: cfg.Dcp.IsDcpModeFinite(),
		bulk:     bulkProcessor,
	})

	collector := metric.NewMetricCollector(bulkProcessor)
	hookedCollector := &shutdownHookCollector{
		Collector: collector,
		onClose: func() {
			conn.beginShutdown()
		},
	}
	collectors := make([]prometheus.Collector, 0, 1+len(opts.metricCollectors))
	collectors = append(collectors, hookedCollector)
	collectors = append(collectors, opts.metricCollectors...)
	dcpClient.SetMetricCollectors(collectors...)

	return conn, nil
}

func newParallelDefaultBatchMapper(concurrency int) BatchMapper {
	workers := min(max(concurrency, 1), runtime.GOMAXPROCS(0))
	const minParallelItems = 64
	return func(batch *models.Batch) [][]mongodb.Model {
		n := len(batch.Items)
		out := make([][]mongodb.Model, n)
		if n < minParallelItems || workers <= 1 {
			for i := range n {
				if ev, ok := batchItemToEvent(&batch.Items[i]); ok {
					out[i] = DefaultMapper(ev)
				}
			}
			return out
		}

		w := min(workers, n)
		chunk := (n + w - 1) / w
		var wg sync.WaitGroup
		for start := 0; start < n; start += chunk {
			end := min(start+chunk, n)
			wg.Add(1)
			go func(s, e int) {
				defer wg.Done()
				for i := s; i < e; i++ {
					if ev, ok := batchItemToEvent(&batch.Items[i]); ok {
						out[i] = DefaultMapper(ev)
					}
				}
			}(start, end)
		}
		wg.Wait()
		return out
	}
}

func printConfiguration(cfg config.MongoDB) {
	b, err := json.Marshal(cfg)
	if err != nil {
		logger.Log.Error("error while marshaling mongodb configuration", "error", err)
		return
	}
	logger.Log.Info("using mongodb config", "config", string(b))
}

// ConnectorBuilder configures and builds a Couchbase DCP-to-MongoDB Connector.
type ConnectorBuilder struct {
	config              any
	mapper              Mapper
	batchMapper         BatchMapper
	sinkResponseHandler bulk.SinkResponseHandler
	mongoClient         *mongo.Client
	md                  md.Metadata
	mdFunc              func(client dcpCouchbase.Client) md.Metadata
	customLogger        *slog.Logger
	metricCollectors    []prometheus.Collector
	mapperSet           bool
	loggerSet           bool
}

func NewConnectorBuilder(cf any) ConnectorBuilder {
	return ConnectorBuilder{
		config: cf,
		mapper: DefaultMapper,
	}
}

func (c ConnectorBuilder) SetMapper(mapper Mapper) ConnectorBuilder {
	c.mapper = mapper
	c.batchMapper = nil
	c.mapperSet = true
	return c
}

func (c ConnectorBuilder) SetBatchMapper(batchMapper BatchMapper) ConnectorBuilder {
	c.batchMapper = batchMapper
	c.mapper = nil
	c.mapperSet = true
	return c
}

func (c ConnectorBuilder) SetSinkResponseHandler(handler bulk.SinkResponseHandler) ConnectorBuilder {
	c.sinkResponseHandler = handler
	return c
}

func (c ConnectorBuilder) SetClient(client *mongo.Client) ConnectorBuilder {
	c.mongoClient = client
	return c
}

func (c ConnectorBuilder) SetMetadata(metadata md.Metadata) ConnectorBuilder {
	c.md = metadata
	c.mdFunc = nil
	return c
}

func (c ConnectorBuilder) SetMetadataFunc(fn func(client dcpCouchbase.Client) md.Metadata) ConnectorBuilder {
	c.mdFunc = fn
	c.md = nil
	return c
}

func (c ConnectorBuilder) SetLogger(l *slog.Logger) ConnectorBuilder {
	c.customLogger = l
	c.loggerSet = true
	return c
}

func (c ConnectorBuilder) SetMetricCollectors(collectors ...prometheus.Collector) ConnectorBuilder {
	c.metricCollectors = append(slices.Clone(c.metricCollectors), collectors...)
	return c
}

func (c ConnectorBuilder) Build() (Connector, error) {
	return newConnector(c.config, connectorOptions{
		mapper:              c.mapper,
		batchMapper:         c.batchMapper,
		sinkResponseHandler: c.sinkResponseHandler,
		mongoClient:         c.mongoClient,
		md:                  c.md,
		mdFunc:              c.mdFunc,
		customLogger:        c.customLogger,
		metricCollectors:    slices.Clone(c.metricCollectors),
		mapperSet:           c.mapperSet,
		loggerSet:           c.loggerSet,
	})
}
