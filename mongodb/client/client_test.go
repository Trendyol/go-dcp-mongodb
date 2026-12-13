package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeURI(t *testing.T) {
	assert.Equal(t, "", NormalizeURI(""))
	assert.Equal(t, "", NormalizeURI("   "))
	assert.Equal(t, "mongodb://localhost:27017", NormalizeURI("localhost:27017"))
	assert.Equal(t, "mongodb://localhost:27017", NormalizeURI("mongodb://localhost:27017"))
	assert.Equal(t, "MONGODB://localhost:27017", NormalizeURI("  MONGODB://localhost:27017 "))
	assert.Equal(t, "mongodb+srv://cluster.example.net/db", NormalizeURI("mongodb+srv://cluster.example.net/db"))
}

func generateTestCertPEM(t *testing.T, dir string) (caPath, certPath, keyPath string) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyBytes, err := x509.MarshalECPrivateKey(priv)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	caPath = filepath.Join(dir, "ca.pem")
	certPath = filepath.Join(dir, "client.pem")
	keyPath = filepath.Join(dir, "client.key")

	require.NoError(t, os.WriteFile(caPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))
	return caPath, certPath, keyPath
}

func TestBuildClientOptions(t *testing.T) {
	t.Run("missing URI", func(t *testing.T) {
		_, err := BuildClientOptions(config.MongoDB{})
		require.Error(t, err)
	})

	t.Run("full options with TLS, auth, pool, timeouts, writeConcern", func(t *testing.T) {
		caPath, certPath, keyPath := generateTestCertPEM(t, t.TempDir())
		direct := true
		journal := true

		cfg := config.MongoDB{
			AppName: "my-connector",
			Connection: config.Connection{
				URI:           "localhost:27017",
				Database:      "appdb",
				Username:      "alice",
				Password:      "secret",
				AuthSource:    "admin",
				AuthMechanism: "SCRAM-SHA-256",
				Direct:        &direct,
			},
			ConnectionPool: config.ConnectionPool{
				MaxPoolSize:   64,
				MinPoolSize:   4,
				MaxIdleTimeMS: 120000,
			},
			Timeouts: config.Timeouts{
				ConnectTimeoutMS:         3000,
				ServerSelectionTimeoutMS: 5000,
				SocketTimeoutMS:          7000,
			},
			TLS: config.TLSConfig{
				Enable:     true,
				CAPath:     caPath,
				CertPath:   certPath,
				KeyPath:    keyPath,
				ServerName: "mongo.internal",
			},
			WriteConcern: config.WriteConcernConfig{
				W:          "majority",
				Journal:    &journal,
				WTimeoutMS: 2500,
			},
		}

		opts, err := BuildClientOptions(cfg)
		require.NoError(t, err)
		require.NotNil(t, opts)
		assert.Equal(t, "my-connector", *opts.AppName)
		assert.True(t, *opts.Direct)
		assert.Equal(t, "admin", opts.Auth.AuthSource)
		assert.Equal(t, "SCRAM-SHA-256", opts.Auth.AuthMechanism)
		require.NotNil(t, opts.TLSConfig)
		assert.Equal(t, uint16(tls.VersionTLS12), opts.TLSConfig.MinVersion)
		assert.Equal(t, "mongo.internal", opts.TLSConfig.ServerName)
		assert.Len(t, opts.TLSConfig.Certificates, 1)
		assert.NotNil(t, opts.TLSConfig.RootCAs)
		require.NotNil(t, opts.WriteConcern)
		assert.Equal(t, "majority", opts.WriteConcern.W)
		assert.True(t, *opts.WriteConcern.Journal)
	})

	t.Run("default AuthSource falls back to Database and mechanism-only auth works", func(t *testing.T) {
		cfg := config.MongoDB{
			Connection: config.Connection{
				URI:      "mongodb://localhost:27017",
				Database: "mydb",
				Username: "u",
				Password: "p",
			},
		}
		opts, err := BuildClientOptions(cfg)
		require.NoError(t, err)
		assert.Equal(t, "mydb", opts.Auth.AuthSource)

		cfg2 := config.MongoDB{
			Connection: config.Connection{
				URI:           "mongodb://localhost:27017",
				Database:      "mydb",
				AuthMechanism: "MONGODB-X509",
			},
		}
		opts2, err := BuildClientOptions(cfg2)
		require.NoError(t, err)
		assert.Equal(t, "MONGODB-X509", opts2.Auth.AuthMechanism)
	})

	t.Run("numeric and custom tag writeConcern", func(t *testing.T) {
		wc, err := buildWriteConcern(config.WriteConcernConfig{W: "1"})
		require.NoError(t, err)
		assert.Equal(t, 1, wc.W)

		wc, err = buildWriteConcern(config.WriteConcernConfig{W: "dc1"})
		require.NoError(t, err)
		assert.Equal(t, "dc1", wc.W)

		_, err = buildWriteConcern(config.WriteConcernConfig{W: "-2"})
		require.Error(t, err)
	})

	t.Run("TLS errors", func(t *testing.T) {
		_, err := buildTLSConfig(config.TLSConfig{CAPath: "/nonexistent/ca.pem"})
		require.Error(t, err)

		badCA := filepath.Join(t.TempDir(), "bad.pem")
		require.NoError(t, os.WriteFile(badCA, []byte("not-a-pem"), 0o600))
		_, err = buildTLSConfig(config.TLSConfig{CAPath: badCA})
		require.Error(t, err)

		_, err = buildTLSConfig(config.TLSConfig{CertPath: "/only-cert.pem"})
		require.Error(t, err)

		_, err = buildTLSConfig(config.TLSConfig{CertPath: badCA, KeyPath: badCA})
		require.Error(t, err)
	})

	t.Run("invalid URI error redacts password", func(t *testing.T) {
		cfg := config.MongoDB{
			Connection: config.Connection{
				URI:      "mongodb://admin:topsecret@:badport",
				Database: "db",
			},
		}
		_, err := BuildClientOptions(cfg)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "topsecret")
	})
}

func TestNewMongoClient_UnreachableReturnsSanitizedError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	direct := true
	cfg := config.MongoDB{
		Connection: config.Connection{
			URI:      "mongodb://user:mySecretPass@" + addr,
			Database: "testdb",
			Direct:   &direct,
		},
		Timeouts: config.Timeouts{
			ConnectTimeoutMS:         200,
			ServerSelectionTimeoutMS: 200,
			SocketTimeoutMS:          200,
		},
	}

	_, err = NewMongoClient(cfg)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "mySecretPass")
}
