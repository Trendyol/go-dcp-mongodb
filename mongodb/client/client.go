package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/writeconcern"
)

const (
	defaultDisconnectTimeout = 5 * time.Second
	defaultPingTimeout       = 5 * time.Second
)

// NormalizeURI ensures a MongoDB URI has a valid mongodb:// or mongodb+srv:// scheme.
func NormalizeURI(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "mongodb://") || strings.HasPrefix(lower, "mongodb+srv://") {
		return trimmed
	}
	return "mongodb://" + trimmed
}

// BuildClientOptions constructs MongoDB driver client options from the connector configuration.
func BuildClientOptions(cfg config.MongoDB) (*options.ClientOptions, error) {
	uri := NormalizeURI(cfg.Connection.URI)
	if uri == "" {
		return nil, errors.New("mongodb connection uri is required")
	}

	clientOpts := options.Client().ApplyURI(uri)
	clientOpts.SetRetryWrites(true)
	clientOpts.SetRetryReads(true)

	if appName := strings.TrimSpace(cfg.AppName); appName != "" {
		clientOpts.SetAppName(appName)
	}

	if cfg.Connection.Direct != nil {
		clientOpts.SetDirect(*cfg.Connection.Direct)
	}

	if cfg.Connection.Username != "" && cfg.Connection.Password != "" {
		authSource := strings.TrimSpace(cfg.Connection.AuthSource)
		if authSource == "" {
			authSource = cfg.Connection.Database
		}
		cred := options.Credential{
			Username:   cfg.Connection.Username,
			Password:   cfg.Connection.Password,
			AuthSource: authSource,
		}
		if mech := strings.TrimSpace(cfg.Connection.AuthMechanism); mech != "" {
			cred.AuthMechanism = mech
		}
		clientOpts.SetAuth(cred)
	} else if mech := strings.TrimSpace(cfg.Connection.AuthMechanism); mech != "" {
		cred := options.Credential{
			AuthMechanism: mech,
			AuthSource:    strings.TrimSpace(cfg.Connection.AuthSource),
		}
		clientOpts.SetAuth(cred)
	}

	if cfg.TLS.Enabled() {
		tlsCfg, err := buildTLSConfig(cfg.TLS)
		if err != nil {
			return nil, err
		}
		clientOpts.SetTLSConfig(tlsCfg)
	}

	if wc, err := buildWriteConcern(cfg.WriteConcern); err != nil {
		return nil, err
	} else if wc != nil {
		clientOpts.SetWriteConcern(wc)
	}

	if cfg.ConnectionPool.MaxPoolSize > 0 {
		clientOpts.SetMaxPoolSize(cfg.ConnectionPool.MaxPoolSize)
	}
	if cfg.ConnectionPool.MinPoolSize > 0 {
		clientOpts.SetMinPoolSize(cfg.ConnectionPool.MinPoolSize)
	}
	if cfg.ConnectionPool.MaxIdleTimeMS > 0 {
		clientOpts.SetMaxConnIdleTime(time.Duration(cfg.ConnectionPool.MaxIdleTimeMS) * time.Millisecond)
	}

	if cfg.Timeouts.ConnectTimeoutMS > 0 {
		clientOpts.SetConnectTimeout(time.Duration(cfg.Timeouts.ConnectTimeoutMS) * time.Millisecond)
	}
	if cfg.Timeouts.ServerSelectionTimeoutMS > 0 {
		clientOpts.SetServerSelectionTimeout(time.Duration(cfg.Timeouts.ServerSelectionTimeoutMS) * time.Millisecond)
	}
	if cfg.Timeouts.SocketTimeoutMS > 0 {
		clientOpts.SetSocketTimeout(time.Duration(cfg.Timeouts.SocketTimeoutMS) * time.Millisecond)
	}

	if err := clientOpts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid mongodb client options: %s", config.SanitizeCredentialsInText(err.Error()))
	}

	return clientOpts, nil
}

func buildTLSConfig(cfg config.TLSConfig) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         strings.TrimSpace(cfg.ServerName),
		InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // Explicitly opt-in via tls.insecureSkipVerify config.
	}

	if caPath := strings.TrimSpace(cfg.CAPath); caPath != "" {
		caPEM, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read mongodb TLS CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("failed to parse mongodb TLS CA PEM from %q", caPath)
		}
		tlsCfg.RootCAs = pool
	}

	certPath := strings.TrimSpace(cfg.CertPath)
	keyPath := strings.TrimSpace(cfg.KeyPath)
	if certPath != "" || keyPath != "" {
		if certPath == "" || keyPath == "" {
			return nil, errors.New("mongodb TLS certPath and keyPath must be provided together")
		}
		cert, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("failed to load mongodb TLS client keypair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	return tlsCfg, nil
}

func buildWriteConcern(cfg config.WriteConcernConfig) (*writeconcern.WriteConcern, error) {
	w := strings.TrimSpace(cfg.W)
	if w == "" && cfg.Journal == nil && cfg.WTimeoutMS == 0 {
		return nil, nil
	}
	wc := &writeconcern.WriteConcern{}
	if w != "" {
		if strings.EqualFold(w, "majority") {
			wc.W = "majority"
		} else if n, err := strconv.Atoi(w); err == nil {
			if n < 0 {
				return nil, fmt.Errorf("invalid mongodb writeConcern w=%q: cannot be negative", w)
			}
			wc.W = n
		} else {
			wc.W = w
		}
	}
	if cfg.Journal != nil {
		wc.Journal = cfg.Journal
	}
	if cfg.WTimeoutMS > 0 {
		wc.WTimeout = time.Duration(cfg.WTimeoutMS) * time.Millisecond
	}
	return wc, nil
}

// NewMongoClient connects to MongoDB, verifies connectivity with a bounded Ping, and returns the client.
func NewMongoClient(cfg config.MongoDB) (*mongo.Client, error) {
	clientOpts, err := BuildClientOptions(cfg)
	if err != nil {
		return nil, err
	}

	connectTimeout := defaultPingTimeout
	if cfg.Timeouts.ConnectTimeoutMS > 0 {
		connectTimeout = time.Duration(cfg.Timeouts.ConnectTimeoutMS) * time.Millisecond
	}
	connectCtx, connectCancel := context.WithTimeout(context.Background(), connectTimeout)
	defer connectCancel()

	mongoClient, err := mongo.Connect(connectCtx, clientOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to mongodb: %s", config.SanitizeCredentialsInText(err.Error()))
	}

	pingTimeout := defaultPingTimeout
	if cfg.Timeouts.ConnectTimeoutMS > 0 {
		pingTimeout = min(time.Duration(cfg.Timeouts.ConnectTimeoutMS)*time.Millisecond, 10*time.Second)
	}
	pingCtx, pingCancel := context.WithTimeout(context.Background(), pingTimeout)
	defer pingCancel()

	if err = mongoClient.Ping(pingCtx, nil); err != nil {
		discCtx, discCancel := context.WithTimeout(context.Background(), defaultDisconnectTimeout)
		defer discCancel()
		_ = mongoClient.Disconnect(discCtx)
		return nil, fmt.Errorf("failed to ping mongodb: %s", config.SanitizeCredentialsInText(err.Error()))
	}

	return mongoClient, nil
}
