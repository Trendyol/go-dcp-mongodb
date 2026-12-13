package config

import (
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig_ApplyDefaults(t *testing.T) {
	t.Run("applies all defaults", func(t *testing.T) {
		cfg := &Config{}
		cfg.ApplyDefaults()

		assert.Equal(t, DefaultDcpPriority, cfg.Dcp.Dcp.Config.Priority)
		assert.Equal(t, "auto", cfg.Dcp.Checkpoint.Type)
		assert.Equal(t, DefaultAppName, cfg.MongoDB.AppName)
		assert.Equal(t, DefaultTickerDuration, cfg.MongoDB.Batch.TickerDuration)
		assert.Equal(t, DefaultMessageCountLimit, cfg.MongoDB.Batch.MessageCountLimit)
		assert.Equal(t, DefaultByteSizeLimit, cfg.MongoDB.Batch.ByteSizeLimit)
		assert.Equal(t, DefaultConcurrentRequest, cfg.MongoDB.Batch.ConcurrentRequest)
		assert.Equal(t, DefaultMaxBulkWriteOps, cfg.MongoDB.Batch.MaxBulkWriteOps)
		assert.Equal(t, DefaultMaxPoolSize, cfg.MongoDB.ConnectionPool.MaxPoolSize)
		assert.Equal(t, DefaultMinPoolSize, cfg.MongoDB.ConnectionPool.MinPoolSize)
		assert.Equal(t, DefaultMaxIdleTimeMS, cfg.MongoDB.ConnectionPool.MaxIdleTimeMS)
		assert.Equal(t, DefaultConnectTimeoutMS, cfg.MongoDB.Timeouts.ConnectTimeoutMS)
		assert.Equal(t, DefaultServerSelectMS, cfg.MongoDB.Timeouts.ServerSelectionTimeoutMS)
		assert.Equal(t, DefaultSocketTimeoutMS, cfg.MongoDB.Timeouts.SocketTimeoutMS)
		assert.Equal(t, DefaultBulkTimeoutMS, cfg.MongoDB.Timeouts.BulkRequestTimeoutMS)
		assert.Equal(t, DefaultMaxRetries, cfg.MongoDB.RetryPolicy.MaxRetries)
		assert.Equal(t, DefaultMinRetryDelay, cfg.MongoDB.RetryPolicy.MinRetryDelay)
		assert.Equal(t, DefaultMaxRetryDelay, cfg.MongoDB.RetryPolicy.MaxRetryDelay)
	})

	t.Run("preserves existing values and clamps maxRetryDelay", func(t *testing.T) {
		cfg := &Config{
			MongoDB: MongoDB{
				AppName: "custom-app",
				Batch: BatchConfig{
					TickerDuration:    5 * time.Second,
					MessageCountLimit: 500,
					ByteSizeLimit:     "4mb",
					ConcurrentRequest: 2,
					MaxBulkWriteOps:   250,
				},
				ConnectionPool: ConnectionPool{
					MaxPoolSize:   50,
					MinPoolSize:   10,
					MaxIdleTimeMS: 600000,
				},
				Timeouts: Timeouts{
					ConnectTimeoutMS:         5000,
					ServerSelectionTimeoutMS: 15000,
					SocketTimeoutMS:          15000,
					BulkRequestTimeoutMS:     20000,
				},
				RetryPolicy: RetryPolicy{
					MaxRetries:    -1,
					MinRetryDelay: 500 * time.Millisecond,
					MaxRetryDelay: 200 * time.Millisecond,
				},
			},
		}
		cfg.Dcp.Dcp.Config.Priority = "low"
		cfg.Dcp.Checkpoint.Type = "manual"
		cfg.ApplyDefaults()

		assert.Equal(t, "low", cfg.Dcp.Dcp.Config.Priority)
		assert.Equal(t, "manual", cfg.Dcp.Checkpoint.Type)
		assert.Equal(t, "custom-app", cfg.MongoDB.AppName)
		assert.Equal(t, 5*time.Second, cfg.MongoDB.Batch.TickerDuration)
		assert.Equal(t, 500, cfg.MongoDB.Batch.MessageCountLimit)
		assert.Equal(t, "4mb", cfg.MongoDB.Batch.ByteSizeLimit)
		assert.Equal(t, 2, cfg.MongoDB.Batch.ConcurrentRequest)
		assert.Equal(t, 250, cfg.MongoDB.Batch.MaxBulkWriteOps)
		assert.Equal(t, 0, cfg.MongoDB.RetryPolicy.EffectiveMaxRetries())
		assert.Equal(t, 500*time.Millisecond, cfg.MongoDB.RetryPolicy.MaxRetryDelay)
	})
}

func TestNormalizeCheckpointType(t *testing.T) {
	v, err := NormalizeCheckpointType("")
	require.NoError(t, err)
	assert.Equal(t, "auto", v)

	v, err = NormalizeCheckpointType("  AUTO ")
	require.NoError(t, err)
	assert.Equal(t, "auto", v)

	v, err = NormalizeCheckpointType("Manual")
	require.NoError(t, err)
	assert.Equal(t, "manual", v)

	_, err = NormalizeCheckpointType("periodic")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid checkpoint.type")
}

func TestBatchConfig_ParseByteSizeLimit(t *testing.T) {
	tests := []struct {
		name      string
		val       any
		want      int
		expectErr bool
	}{
		{name: "nil defaults to 10 MiB", val: nil, want: DefaultByteSizeLimit},
		{name: "int", val: 4096, want: 4096},
		{name: "int64", val: int64(8192), want: 8192},
		{name: "uint64", val: uint64(16384), want: 16384},
		{name: "float64 whole", val: float64(2048), want: 2048},
		{name: "float64 fractional", val: 12.5, expectErr: true},
		{name: "string mb", val: "10mb", want: 10 << 20},
		{name: "string MiB", val: "4 MiB", want: 4 << 20},
		{name: "string kb", val: "512kb", want: 512 << 10},
		{name: "string kib", val: "2kib", want: 2 << 10},
		{name: "string gb", val: "1gb", want: 1 << 30},
		{name: "string gib", val: "1gib", want: 1 << 30},
		{name: "string bytes suffix", val: "1024b", want: 1024},
		{name: "string plain number", val: "65536", want: 65536},
		{name: "empty string", val: "  ", expectErr: true},
		{name: "bad string", val: "abc", expectErr: true},
		{name: "zero int", val: 0, expectErr: true},
		{name: "negative int", val: -1, expectErr: true},
		{name: "negative string", val: "-5mb", expectErr: true},
		{name: "exceeds max int", val: maxByteSizeLimit + 1, expectErr: true},
		{name: "exceeds max uint64", val: uint64(maxByteSizeLimit + 1), expectErr: true},
		{name: "exceeds max string", val: "2gb", expectErr: true},
		{name: "unsupported type", val: true, expectErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := BatchConfig{ByteSizeLimit: tt.val}
			got, err := b.ParseByteSizeLimit()
			if tt.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestConfig_Clone(t *testing.T) {
	var nilCfg *Config
	assert.Nil(t, nilCfg.Clone())

	ordered := true
	direct := true
	journal := true
	dur := 5 * time.Second
	orig := &Config{
		MongoDB: MongoDB{
			CollectionMapping: map[string]string{"_default": "col1"},
			ShardKeys:         []string{"tenant.id"},
			Ordered:           &ordered,
			Connection:        Connection{Direct: &direct},
			Batch:             BatchConfig{CommitTickerDuration: &dur},
			WriteConcern:      WriteConcernConfig{Journal: &journal},
		},
	}

	cp := orig.Clone()
	cp.MongoDB.CollectionMapping["_default"] = "mutated"
	cp.MongoDB.ShardKeys[0] = "mutated"
	*cp.MongoDB.Ordered = false
	*cp.MongoDB.Connection.Direct = false
	*cp.MongoDB.Batch.CommitTickerDuration = 99 * time.Second
	*cp.MongoDB.WriteConcern.Journal = false

	assert.Equal(t, "col1", orig.MongoDB.CollectionMapping["_default"])
	assert.Equal(t, "tenant.id", orig.MongoDB.ShardKeys[0])
	assert.True(t, orig.MongoDB.IsOrdered())
	assert.True(t, *orig.MongoDB.Connection.Direct)
	assert.Equal(t, 5*time.Second, *orig.MongoDB.Batch.CommitTickerDuration)
	assert.True(t, *orig.MongoDB.WriteConcern.Journal)
}

func TestConfig_Validate(t *testing.T) {
	validBase := func() *Config {
		return &Config{
			MongoDB: MongoDB{
				Connection: Connection{
					URI:      "mongodb://localhost:27017",
					Database: "testdb",
				},
				CollectionMapping: map[string]string{"_default": "testcollection"},
				ConnectionPool:    ConnectionPool{MaxPoolSize: 100, MinPoolSize: 5},
			},
		}
	}

	t.Run("valid config", func(t *testing.T) {
		assert.NoError(t, validBase().Validate())
	})

	t.Run("valid config with fallback Collection instead of CollectionMapping", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.CollectionMapping = nil
		cfg.MongoDB.Collection = "fallback"
		assert.NoError(t, cfg.Validate())
	})

	t.Run("invalid checkpoint type", func(t *testing.T) {
		cfg := validBase()
		cfg.Dcp.Checkpoint.Type = "bogus"
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "checkpoint.type")
	})

	t.Run("missing URI", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.Connection.URI = ""
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "uri is required")
	})

	t.Run("missing database", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.Connection.Database = "  "
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "database is required")
	})

	t.Run("half credentials", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.Connection.Username = "u"
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "username and password must be provided together")

		cfg.MongoDB.Connection.Username = ""
		cfg.MongoDB.Connection.Password = "p"
		err = cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "username and password must be provided together")
	})

	t.Run("missing collectionMapping and Collection", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.CollectionMapping = map[string]string{}
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "collectionMapping is required")
	})

	t.Run("empty entry in collectionMapping", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.CollectionMapping["_default"] = "  "
		require.Error(t, cfg.Validate())
	})

	t.Run("empty shardKey", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.ShardKeys = []string{"customer.id", " "}
		require.Error(t, cfg.Validate())
	})

	t.Run("invalid connectionPool", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.ConnectionPool.MinPoolSize = 10
		cfg.MongoDB.ConnectionPool.MaxPoolSize = 5
		err := cfg.Validate()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "minPoolSize (10) cannot be greater than maxPoolSize (5)")

		cfg.MongoDB.ConnectionPool.MinPoolSize = 1
		cfg.MongoDB.ConnectionPool.MaxIdleTimeMS = -1
		require.Error(t, cfg.Validate())
	})

	t.Run("invalid TLS", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.TLS.CertPath = "/tmp/cert.pem"
		require.Error(t, cfg.Validate())
		assert.True(t, cfg.MongoDB.TLS.Enabled())
	})

	t.Run("invalid batch settings", func(t *testing.T) {
		cases := []func(*BatchConfig){
			func(b *BatchConfig) { b.MessageCountLimit = -1 },
			func(b *BatchConfig) { b.MessageCountLimit = maxMessageCountLimit + 1 },
			func(b *BatchConfig) { b.ConcurrentRequest = -1 },
			func(b *BatchConfig) { b.ConcurrentRequest = maxConcurrentRequest + 1 },
			func(b *BatchConfig) { b.MaxBulkWriteOps = -1 },
			func(b *BatchConfig) { b.MaxBulkWriteOps = maxBulkWriteOpsLimit + 1 },
			func(b *BatchConfig) { b.TickerDuration = -time.Second },
			func(b *BatchConfig) { b.ByteSizeLimit = "invalid" },
		}
		for _, mutate := range cases {
			cfg := validBase()
			mutate(&cfg.MongoDB.Batch)
			require.Error(t, cfg.Validate())
		}
	})

	t.Run("invalid timeouts", func(t *testing.T) {
		cases := []func(*Timeouts){
			func(x *Timeouts) { x.ConnectTimeoutMS = -1 },
			func(x *Timeouts) { x.ServerSelectionTimeoutMS = -1 },
			func(x *Timeouts) { x.SocketTimeoutMS = -1 },
			func(x *Timeouts) { x.BulkRequestTimeoutMS = -1 },
		}
		for _, mutate := range cases {
			cfg := validBase()
			mutate(&cfg.MongoDB.Timeouts)
			require.Error(t, cfg.Validate())
		}
	})

	t.Run("invalid writeConcern", func(t *testing.T) {
		cfg := validBase()
		cfg.MongoDB.WriteConcern.WTimeoutMS = -1
		require.Error(t, cfg.Validate())

		cfg = validBase()
		cfg.MongoDB.WriteConcern.W = "-1"
		require.Error(t, cfg.Validate())

		cfg = validBase()
		cfg.MongoDB.WriteConcern.W = "majority"
		require.NoError(t, cfg.Validate())
	})

	t.Run("invalid retryPolicy", func(t *testing.T) {
		cases := []func(*RetryPolicy){
			func(r *RetryPolicy) { r.MaxRetries = -2 },
			func(r *RetryPolicy) { r.MaxRetries = maxRetriesLimit + 1 },
			func(r *RetryPolicy) { r.MinRetryDelay = -time.Millisecond },
			func(r *RetryPolicy) { r.MaxRetryDelay = -time.Millisecond },
			func(r *RetryPolicy) {
				r.MinRetryDelay = 2 * time.Second
				r.MaxRetryDelay = time.Second
			},
		}
		for _, mutate := range cases {
			cfg := validBase()
			mutate(&cfg.MongoDB.RetryPolicy)
			require.Error(t, cfg.Validate())
		}
	})

	t.Run("ValidateRuntime skips URI validation when client is injected", func(t *testing.T) {
		m := MongoDB{
			Connection:        Connection{Database: "testdb"},
			CollectionMapping: map[string]string{"_default": "col"},
		}
		assert.NoError(t, m.ValidateRuntime())
		m.Connection.Database = ""
		assert.Error(t, m.ValidateRuntime())
	})
}

func TestRedaction(t *testing.T) {
	assert.Equal(t, "", SanitizeCredentialsInText(""))
	assert.Equal(t, "", SanitizeURI("   "))
	assert.Equal(t, "localhost:27017", SanitizeURI("localhost:27017"))
	assert.Equal(t, "user:REDACTED@localhost:27017/db", SanitizeURI("user:secret@localhost:27017/db"))
	assert.Equal(t,
		"mongodb://alice:REDACTED@mongo1:27017,mongo2:27017/app?tls=true",
		SanitizeURI("mongodb://alice:s3cr3t@mongo1:27017,mongo2:27017/app?tls=true"),
	)
	assert.Equal(t,
		"mongodb+srv://REDACTED@cluster.example.net/app",
		SanitizeURI("mongodb+srv://tokenOnly@cluster.example.net/app"),
	)
	assert.Equal(t,
		`connect failed for (mongodb://bob:REDACTED@db.local:27017/x) and "mongodb+srv://u:REDACTED@h/y"`,
		SanitizeCredentialsInText(`connect failed for (mongodb://bob:topsecret@db.local:27017/x) and "mongodb+srv://u:p@ss@h/y"`),
	)
	assert.Equal(t,
		"no creds mongodb://localhost:27017/db",
		SanitizeCredentialsInText("no creds mongodb://localhost:27017/db"),
	)
	assert.Equal(t,
		"nested [mongodb://u:REDACTED@h:27017/db(1)[2]{3}], done.",
		SanitizeCredentialsInText("nested [mongodb://u:pw@h:27017/db(1)[2]{3}], done."),
	)

	cfg := Config{
		MongoDB: MongoDB{
			Connection: Connection{
				URI:      "mongodb://admin:supersecret@mongo:27017/app",
				Username: "admin",
				Password: "supersecret",
				Database: "app",
			},
			CollectionMapping: map[string]string{"_default": "items"},
		},
	}

	raw, err := json.Marshal(cfg.MongoDB)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "supersecret")
	assert.Contains(t, string(raw), redactedValue)
	assert.NotContains(t, cfg.MongoDB.String(), "supersecret")
	assert.NotContains(t, cfg.MongoDB.Connection.String(), "supersecret")
	assert.Equal(t, slog.KindString, cfg.MongoDB.LogValue().Kind())
	assert.Equal(t, slog.KindGroup, cfg.MongoDB.Connection.LogValue().Kind())
	assert.Equal(t, slog.KindGroup, cfg.LogValue().Kind())
}

func TestIsEmpty(t *testing.T) {
	assert.True(t, isEmpty(""))
	assert.True(t, isEmpty("   \t\n "))
	assert.False(t, isEmpty("ok"))
}
