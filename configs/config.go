package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Trendyol/go-dcp/config"
)

const (
	DefaultTickerDuration           = time.Second
	DefaultMessageCountLimit        = 1000
	DefaultByteSizeLimit            = 10 * 1024 * 1024 // 10 MiB
	DefaultConcurrentRequest        = 4
	DefaultMaxBulkWriteOps          = 1000
	DefaultMaxPoolSize       uint64 = 100
	DefaultMinPoolSize       uint64 = 5
	DefaultMaxIdleTimeMS     int64  = 300000 // 5 minutes
	DefaultConnectTimeoutMS  int64  = 10000  // 10 seconds
	DefaultServerSelectMS    int64  = 30000  // 30 seconds
	DefaultSocketTimeoutMS   int64  = 30000  // 30 seconds
	DefaultBulkTimeoutMS     int64  = 30000  // 30 seconds
	DefaultMaxRetries               = 3
	DefaultMinRetryDelay            = 100 * time.Millisecond
	DefaultMaxRetryDelay            = time.Second
	DefaultAppName                  = "go-dcp-mongodb"
	DefaultDcpPriority              = "high"

	checkpointTypeAuto   = "auto"
	checkpointTypeManual = "manual"

	maxMessageCountLimit = 1_000_000
	maxByteSizeLimit     = 1 << 30 // 1 GiB
	maxConcurrentRequest = 256
	maxBulkWriteOpsLimit = 100_000
	maxRetriesLimit      = 100
)

type Config struct {
	MongoDB MongoDB    `yaml:"mongodb" mapstructure:"mongodb"`
	Dcp     config.Dcp `yaml:",inline" mapstructure:",squash"`
}

type MongoDB struct {
	CollectionMapping map[string]string  `yaml:"collectionMapping" mapstructure:"collectionMapping"`
	Connection        Connection         `yaml:"connection" mapstructure:"connection"`
	Collection        string             `yaml:"collection,omitempty" mapstructure:"collection"`
	AppName           string             `yaml:"appName,omitempty" mapstructure:"appName"`
	ShardKeys         []string           `yaml:"shardKeys,omitempty" mapstructure:"shardKeys"`
	Batch             BatchConfig        `yaml:"batch" mapstructure:"batch"`
	Timeouts          Timeouts           `yaml:"timeouts" mapstructure:"timeouts"`
	ConnectionPool    ConnectionPool     `yaml:"connectionPool" mapstructure:"connectionPool"`
	TLS               TLSConfig          `yaml:"tls,omitempty" mapstructure:"tls"`
	WriteConcern      WriteConcernConfig `yaml:"writeConcern,omitempty" mapstructure:"writeConcern"`
	RetryPolicy       RetryPolicy        `yaml:"retryPolicy,omitempty" mapstructure:"retryPolicy"`
	Ordered           *bool              `yaml:"ordered,omitempty" mapstructure:"ordered"`
}

type Connection struct {
	URI           string `yaml:"uri" mapstructure:"uri"`
	Username      string `yaml:"username,omitempty" mapstructure:"username"`
	Password      string `yaml:"password,omitempty" mapstructure:"password"`
	Database      string `yaml:"database" mapstructure:"database"`
	AuthSource    string `yaml:"authSource,omitempty" mapstructure:"authSource"`
	AuthMechanism string `yaml:"authMechanism,omitempty" mapstructure:"authMechanism"`
	Direct        *bool  `yaml:"direct,omitempty" mapstructure:"direct"`
}

type BatchConfig struct {
	ByteSizeLimit        any            `yaml:"byteSizeLimit" mapstructure:"byteSizeLimit"`
	CommitTickerDuration *time.Duration `yaml:"commitTickerDuration,omitempty" mapstructure:"commitTickerDuration"`
	MessageCountLimit    int            `yaml:"messageCountLimit" mapstructure:"messageCountLimit"`
	ConcurrentRequest    int            `yaml:"concurrentRequest" mapstructure:"concurrentRequest"`
	MaxBulkWriteOps      int            `yaml:"maxBulkWriteOps,omitempty" mapstructure:"maxBulkWriteOps"`
	TickerDuration       time.Duration  `yaml:"tickerDuration" mapstructure:"tickerDuration"`
}

type ConnectionPool struct {
	MaxPoolSize   uint64 `yaml:"maxPoolSize" mapstructure:"maxPoolSize"`
	MinPoolSize   uint64 `yaml:"minPoolSize" mapstructure:"minPoolSize"`
	MaxIdleTimeMS int64  `yaml:"maxIdleTimeMS" mapstructure:"maxIdleTimeMS"`
}

type Timeouts struct {
	ConnectTimeoutMS         int64 `yaml:"connectTimeoutMS" mapstructure:"connectTimeoutMS"`
	ServerSelectionTimeoutMS int64 `yaml:"serverSelectionTimeoutMS" mapstructure:"serverSelectionTimeoutMS"`
	SocketTimeoutMS          int64 `yaml:"socketTimeoutMS" mapstructure:"socketTimeoutMS"`
	BulkRequestTimeoutMS     int64 `yaml:"bulkRequestTimeoutMS" mapstructure:"bulkRequestTimeoutMS"`
}

// TLSConfig configures TLS/mTLS for MongoDB connections (TLS 1.2+ minimum).
type TLSConfig struct {
	CAPath             string `yaml:"caPath,omitempty" mapstructure:"caPath"`
	CertPath           string `yaml:"certPath,omitempty" mapstructure:"certPath"`
	KeyPath            string `yaml:"keyPath,omitempty" mapstructure:"keyPath"`
	ServerName         string `yaml:"serverName,omitempty" mapstructure:"serverName"`
	Enable             bool   `yaml:"enable,omitempty" mapstructure:"enable"`
	InsecureSkipVerify bool   `yaml:"insecureSkipVerify,omitempty" mapstructure:"insecureSkipVerify"`
}

// WriteConcernConfig configures MongoDB write concern for bulk operations.
type WriteConcernConfig struct {
	W          string `yaml:"w,omitempty" mapstructure:"w"`
	Journal    *bool  `yaml:"journal,omitempty" mapstructure:"journal"`
	WTimeoutMS int64  `yaml:"wTimeoutMS,omitempty" mapstructure:"wTimeoutMS"`
}

// RetryPolicy configures application-level retries for transient MongoDB errors.
// Set MaxRetries to -1 to disable application-level retries.
type RetryPolicy struct {
	MaxRetries    int           `yaml:"maxRetries,omitempty" mapstructure:"maxRetries"`
	MinRetryDelay time.Duration `yaml:"minRetryDelay,omitempty" mapstructure:"minRetryDelay"`
	MaxRetryDelay time.Duration `yaml:"maxRetryDelay,omitempty" mapstructure:"maxRetryDelay"`
}

// NormalizeCheckpointType normalizes and validates checkpoint.type.
// Empty values default to go-dcp's native "auto" ack-gated checkpointing.
func NormalizeCheckpointType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", checkpointTypeAuto:
		return checkpointTypeAuto, nil
	case checkpointTypeManual:
		return checkpointTypeManual, nil
	default:
		return "", fmt.Errorf("invalid checkpoint.type %q: must be %q or %q", raw, checkpointTypeAuto, checkpointTypeManual)
	}
}

// Clone returns a deep copy of the configuration so callers' structs are never mutated.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	cp.MongoDB = c.MongoDB.Clone()
	return &cp
}

// Clone returns a deep copy of the MongoDB configuration.
func (m MongoDB) Clone() MongoDB {
	cp := m
	if m.CollectionMapping != nil {
		cp.CollectionMapping = maps.Clone(m.CollectionMapping)
	}
	if m.ShardKeys != nil {
		cp.ShardKeys = slices.Clone(m.ShardKeys)
	}
	if m.Ordered != nil {
		v := *m.Ordered
		cp.Ordered = &v
	}
	if m.Connection.Direct != nil {
		v := *m.Connection.Direct
		cp.Connection.Direct = &v
	}
	if m.Batch.CommitTickerDuration != nil {
		v := *m.Batch.CommitTickerDuration
		cp.Batch.CommitTickerDuration = &v
	}
	if m.WriteConcern.Journal != nil {
		v := *m.WriteConcern.Journal
		cp.WriteConcern.Journal = &v
	}
	return cp
}

func (c *Config) ApplyDefaults() {
	if strings.TrimSpace(c.Dcp.Dcp.Config.Priority) == "" {
		c.Dcp.Dcp.Config.Priority = DefaultDcpPriority
	}
	if strings.TrimSpace(c.Dcp.Checkpoint.Type) == "" {
		c.Dcp.Checkpoint.Type = checkpointTypeAuto
	}

	c.MongoDB.ApplyDefaults()
}

func (m *MongoDB) ApplyDefaults() {
	if strings.TrimSpace(m.AppName) == "" {
		m.AppName = DefaultAppName
	}

	if m.Batch.TickerDuration == 0 {
		m.Batch.TickerDuration = DefaultTickerDuration
	}

	if m.Batch.MessageCountLimit == 0 {
		m.Batch.MessageCountLimit = DefaultMessageCountLimit
	}

	if m.Batch.ByteSizeLimit == nil {
		m.Batch.ByteSizeLimit = DefaultByteSizeLimit
	}

	if m.Batch.ConcurrentRequest == 0 {
		m.Batch.ConcurrentRequest = DefaultConcurrentRequest
	}

	if m.Batch.MaxBulkWriteOps == 0 {
		m.Batch.MaxBulkWriteOps = DefaultMaxBulkWriteOps
	}

	if m.ConnectionPool.MaxPoolSize == 0 {
		m.ConnectionPool.MaxPoolSize = DefaultMaxPoolSize
	}

	if m.ConnectionPool.MinPoolSize == 0 {
		m.ConnectionPool.MinPoolSize = DefaultMinPoolSize
	}

	if m.ConnectionPool.MaxIdleTimeMS == 0 {
		m.ConnectionPool.MaxIdleTimeMS = DefaultMaxIdleTimeMS
	}

	if m.Timeouts.ConnectTimeoutMS == 0 {
		m.Timeouts.ConnectTimeoutMS = DefaultConnectTimeoutMS
	}

	if m.Timeouts.ServerSelectionTimeoutMS == 0 {
		m.Timeouts.ServerSelectionTimeoutMS = DefaultServerSelectMS
	}

	if m.Timeouts.SocketTimeoutMS == 0 {
		m.Timeouts.SocketTimeoutMS = DefaultSocketTimeoutMS
	}

	if m.Timeouts.BulkRequestTimeoutMS == 0 {
		m.Timeouts.BulkRequestTimeoutMS = DefaultBulkTimeoutMS
	}

	if m.RetryPolicy.MaxRetries == 0 {
		m.RetryPolicy.MaxRetries = DefaultMaxRetries
	}

	if m.RetryPolicy.MinRetryDelay == 0 {
		m.RetryPolicy.MinRetryDelay = DefaultMinRetryDelay
	}

	if m.RetryPolicy.MaxRetryDelay == 0 {
		m.RetryPolicy.MaxRetryDelay = DefaultMaxRetryDelay
	}
	if m.RetryPolicy.MaxRetryDelay < m.RetryPolicy.MinRetryDelay {
		m.RetryPolicy.MaxRetryDelay = m.RetryPolicy.MinRetryDelay
	}
}

// EffectiveMaxRetries returns the configured retry count (0 when disabled via -1).
func (r RetryPolicy) EffectiveMaxRetries() int {
	if r.MaxRetries < 0 {
		return 0
	}
	return r.MaxRetries
}

// IsOrdered returns whether MongoDB BulkWrite ordered mode is enabled (default false).
func (m MongoDB) IsOrdered() bool {
	return m.Ordered != nil && *m.Ordered
}

// ParseByteSizeLimit resolves ByteSizeLimit (int, float64, or human-readable string like "10mb") to bytes.
func (b BatchConfig) ParseByteSizeLimit() (int, error) {
	if b.ByteSizeLimit == nil {
		return DefaultByteSizeLimit, nil
	}
	switch v := b.ByteSizeLimit.(type) {
	case int:
		return validateByteSize(int64(v))
	case int64:
		return validateByteSize(v)
	case uint64:
		if v > maxByteSizeLimit {
			return 0, fmt.Errorf("byteSizeLimit (%d) cannot exceed %d bytes", v, maxByteSizeLimit)
		}
		return validateByteSize(int64(v))
	case float64:
		if v != float64(int64(v)) {
			return 0, fmt.Errorf("byteSizeLimit must be a whole number of bytes, got %v", v)
		}
		return validateByteSize(int64(v))
	case string:
		n, err := parseByteSizeString(v)
		if err != nil {
			return 0, err
		}
		return validateByteSize(n)
	default:
		return 0, fmt.Errorf("unsupported byteSizeLimit type %T", b.ByteSizeLimit)
	}
}

func validateByteSize(n int64) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("byteSizeLimit must be greater than 0, got %d", n)
	}
	if n > maxByteSizeLimit {
		return 0, fmt.Errorf("byteSizeLimit (%d) cannot exceed %d bytes", n, maxByteSizeLimit)
	}
	return int(n), nil
}

func parseByteSizeString(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, errors.New("byteSizeLimit cannot be empty")
	}

	units := []struct {
		suffix string
		mult   int64
	}{
		{"gib", 1 << 30},
		{"gb", 1 << 30},
		{"mib", 1 << 20},
		{"mb", 1 << 20},
		{"kib", 1 << 10},
		{"kb", 1 << 10},
		{"b", 1},
	}

	mult := int64(1)
	numPart := s
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			mult = u.mult
			numPart = strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			break
		}
	}

	n, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byteSizeLimit %q: %w", raw, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("byteSizeLimit must be greater than 0, got %q", raw)
	}
	if n > maxByteSizeLimit/mult {
		return 0, fmt.Errorf("byteSizeLimit %q exceeds maximum %d bytes", raw, maxByteSizeLimit)
	}
	return n * mult, nil
}

func (c *Config) Validate() error {
	if _, err := NormalizeCheckpointType(c.Dcp.Checkpoint.Type); err != nil {
		return err
	}
	if err := c.MongoDB.Validate(); err != nil {
		return fmt.Errorf("mongodb config validation failed: %w", err)
	}
	return nil
}

func (m *MongoDB) Validate() error {
	if err := m.Connection.Validate(); err != nil {
		return fmt.Errorf("connection validation failed: %w", err)
	}

	if err := m.TLS.Validate(); err != nil {
		return fmt.Errorf("tls validation failed: %w", err)
	}

	if err := m.ConnectionPool.Validate(); err != nil {
		return fmt.Errorf("connection pool validation failed: %w", err)
	}

	return m.ValidateRuntime()
}

// ValidateRuntime validates non-connection MongoDB settings (useful when a *mongo.Client is injected via SetClient).
func (m *MongoDB) ValidateRuntime() error {
	if isEmpty(m.Connection.Database) {
		return errors.New("connection validation failed: database is required")
	}

	if len(m.CollectionMapping) == 0 && isEmpty(m.Collection) {
		return errors.New("collectionMapping is required")
	}

	for src, dst := range m.CollectionMapping {
		if isEmpty(src) || isEmpty(dst) {
			return fmt.Errorf("collectionMapping entries must have non-empty key and value (got %q -> %q)", src, dst)
		}
	}

	for _, sk := range m.ShardKeys {
		if isEmpty(sk) {
			return errors.New("shardKeys cannot contain empty entries")
		}
	}

	if err := m.Batch.Validate(); err != nil {
		return fmt.Errorf("batch validation failed: %w", err)
	}

	if err := m.Timeouts.Validate(); err != nil {
		return fmt.Errorf("timeouts validation failed: %w", err)
	}

	if err := m.WriteConcern.Validate(); err != nil {
		return fmt.Errorf("writeConcern validation failed: %w", err)
	}

	if err := m.RetryPolicy.Validate(); err != nil {
		return fmt.Errorf("retryPolicy validation failed: %w", err)
	}

	return nil
}

func (c *Connection) Validate() error {
	if isEmpty(c.URI) {
		return errors.New("uri is required")
	}

	if isEmpty(c.Database) {
		return errors.New("database is required")
	}

	if (!isEmpty(c.Username) && isEmpty(c.Password)) || (isEmpty(c.Username) && !isEmpty(c.Password)) {
		return errors.New("username and password must be provided together")
	}

	return nil
}

func (cp *ConnectionPool) Validate() error {
	if cp.MaxPoolSize > 0 && cp.MinPoolSize > cp.MaxPoolSize {
		return fmt.Errorf("minPoolSize (%d) cannot be greater than maxPoolSize (%d)",
			cp.MinPoolSize, cp.MaxPoolSize)
	}
	if cp.MaxIdleTimeMS < 0 {
		return fmt.Errorf("maxIdleTimeMS (%d) cannot be negative", cp.MaxIdleTimeMS)
	}
	return nil
}

func (b *BatchConfig) Validate() error {
	if b.MessageCountLimit < 0 || b.MessageCountLimit > maxMessageCountLimit {
		return fmt.Errorf("messageCountLimit (%d) must be between 1 and %d", b.MessageCountLimit, maxMessageCountLimit)
	}
	if b.ConcurrentRequest < 0 || b.ConcurrentRequest > maxConcurrentRequest {
		return fmt.Errorf("concurrentRequest (%d) must be between 1 and %d", b.ConcurrentRequest, maxConcurrentRequest)
	}
	if b.MaxBulkWriteOps < 0 || b.MaxBulkWriteOps > maxBulkWriteOpsLimit {
		return fmt.Errorf("maxBulkWriteOps (%d) must be between 1 and %d", b.MaxBulkWriteOps, maxBulkWriteOpsLimit)
	}
	if b.TickerDuration < 0 {
		return fmt.Errorf("tickerDuration (%s) cannot be negative", b.TickerDuration)
	}
	if b.ByteSizeLimit != nil {
		if _, err := b.ParseByteSizeLimit(); err != nil {
			return err
		}
	}
	return nil
}

func (t *Timeouts) Validate() error {
	if t.ConnectTimeoutMS < 0 {
		return fmt.Errorf("connectTimeoutMS (%d) cannot be negative", t.ConnectTimeoutMS)
	}
	if t.ServerSelectionTimeoutMS < 0 {
		return fmt.Errorf("serverSelectionTimeoutMS (%d) cannot be negative", t.ServerSelectionTimeoutMS)
	}
	if t.SocketTimeoutMS < 0 {
		return fmt.Errorf("socketTimeoutMS (%d) cannot be negative", t.SocketTimeoutMS)
	}
	if t.BulkRequestTimeoutMS < 0 {
		return fmt.Errorf("bulkRequestTimeoutMS (%d) cannot be negative", t.BulkRequestTimeoutMS)
	}
	return nil
}

func (t *TLSConfig) Validate() error {
	hasCert := !isEmpty(t.CertPath)
	hasKey := !isEmpty(t.KeyPath)
	if hasCert != hasKey {
		return errors.New("certPath and keyPath must be provided together")
	}
	return nil
}

// Enabled reports whether TLS should be configured on the MongoDB client.
func (t TLSConfig) Enabled() bool {
	return t.Enable || !isEmpty(t.CAPath) || !isEmpty(t.CertPath) || !isEmpty(t.KeyPath) || t.InsecureSkipVerify
}

func (w *WriteConcernConfig) Validate() error {
	if w.WTimeoutMS < 0 {
		return fmt.Errorf("wTimeoutMS (%d) cannot be negative", w.WTimeoutMS)
	}
	if !isEmpty(w.W) && strings.ToLower(strings.TrimSpace(w.W)) != "majority" {
		if n, err := strconv.Atoi(strings.TrimSpace(w.W)); err == nil && n < 0 {
			return fmt.Errorf("w (%q) cannot be negative", w.W)
		}
	}
	return nil
}

func (r *RetryPolicy) Validate() error {
	if r.MaxRetries < -1 || r.MaxRetries > maxRetriesLimit {
		return fmt.Errorf("maxRetries (%d) must be between -1 and %d", r.MaxRetries, maxRetriesLimit)
	}
	if r.MinRetryDelay < 0 {
		return fmt.Errorf("minRetryDelay (%s) cannot be negative", r.MinRetryDelay)
	}
	if r.MaxRetryDelay < 0 {
		return fmt.Errorf("maxRetryDelay (%s) cannot be negative", r.MaxRetryDelay)
	}
	if r.MaxRetryDelay > 0 && r.MinRetryDelay > r.MaxRetryDelay {
		return fmt.Errorf("minRetryDelay (%s) cannot exceed maxRetryDelay (%s)", r.MinRetryDelay, r.MaxRetryDelay)
	}
	return nil
}

func (c Connection) redacted() Connection {
	cp := c
	cp.URI = SanitizeURI(cp.URI)
	if cp.Password != "" {
		cp.Password = redactedValue
	}
	return cp
}

// MarshalJSON marshals Connection with credentials redacted.
func (c Connection) MarshalJSON() ([]byte, error) {
	type alias Connection
	return json.Marshal(alias(c.redacted()))
}

// String returns a redacted JSON representation of Connection.
func (c Connection) String() string {
	b, err := c.MarshalJSON()
	if err != nil {
		return "{}"
	}
	return string(b)
}

// LogValue implements slog.LogValuer to prevent leaking passwords or URI credentials in structured logs.
func (c Connection) LogValue() slog.Value {
	r := c.redacted()
	return slog.GroupValue(
		slog.String("uri", r.URI),
		slog.String("database", r.Database),
		slog.String("username", r.Username),
		slog.String("password", r.Password),
		slog.String("authSource", r.AuthSource),
		slog.String("authMechanism", r.AuthMechanism),
	)
}

func (m MongoDB) redacted() MongoDB {
	cp := m.Clone()
	cp.Connection = cp.Connection.redacted()
	return cp
}

// MarshalJSON marshals MongoDB with credentials redacted.
func (m MongoDB) MarshalJSON() ([]byte, error) {
	type alias MongoDB
	return json.Marshal(alias(m.redacted()))
}

// String returns a redacted JSON representation of MongoDB.
func (m MongoDB) String() string {
	b, err := m.MarshalJSON()
	if err != nil {
		return "{}"
	}
	return string(b)
}

// LogValue implements slog.LogValuer with credentials redacted.
func (m MongoDB) LogValue() slog.Value {
	return slog.StringValue(m.String())
}

// LogValue implements slog.LogValuer with MongoDB and DCP secrets redacted.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Any("mongodb", c.MongoDB),
		slog.String("bucketName", c.Dcp.BucketName),
		slog.String("checkpointType", c.Dcp.Checkpoint.Type),
	)
}

func isEmpty(s string) bool {
	return strings.TrimSpace(s) == ""
}
