//go:build live

package live_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// liveTLSRootCertOptional resolves the CA path used for live TLS verification.
// It returns an empty string when no CA is configured.
func liveTLSRootCertOptional(cfg *kingbase.Config) string {
	if path := os.Getenv("KINGBASE_TEST_SSLROOTCERT"); path != "" {
		return path
	}
	return cfg.SSLRootCert
}

// liveTLSRootCert requires a CA path for the live TLS trust tests.
func liveTLSRootCert(t *testing.T, cfg *kingbase.Config) string {
	t.Helper()
	if path := liveTLSRootCertOptional(cfg); path != "" {
		return path
	}
	t.Skip("set KINGBASE_TEST_SSLROOTCERT (or sslrootcert in KINGBASE_TEST_DSN) for live TLS verification")
	return ""
}

// liveTLSDSN rebuilds the configured deployment DSN with an explicit TLS trust
// policy and optional CA path.
func liveTLSDSN(t *testing.T, cfg *kingbase.Config, mode kingbase.SSLMode, rootCert string, extra ...string) string {
	t.Helper()
	fields := []string{
		"host=" + liveQuoted(cfg.Host),
		"port=" + strconv.Itoa(cfg.Port),
		"user=" + liveQuoted(cfg.User),
		"password=" + liveQuoted(cfg.Password),
		"dbname=" + liveQuoted(cfg.Database),
		"sslmode=" + mode.String(),
		"connect_timeout=15",
	}
	if rootCert != "" {
		fields = append(fields, "sslrootcert="+liveQuoted(rootCert))
	}
	fields = append(fields, extra...)
	dsn := strings.Join(fields, " ")
	if _, err := kingbase.ParseConfig(dsn); err != nil {
		t.Fatalf("generated TLS DSN does not parse: %v", err)
	}
	return dsn
}

// liveTLSSessionActive opens a session with dsn and reports whether the server
// sees the connection as TLS-protected.
func liveTLSSessionActive(t *testing.T, dsn string) bool {
	t.Helper()
	db, err := sql.Open("kingbase", dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	var ssl bool
	if err := conn.QueryRowContext(ctx,
		"SELECT ssl FROM pg_catalog.pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&ssl); err != nil {
		t.Fatalf("TLS session probe: %v", err)
	}
	return ssl
}

// TestLiveTLSModes proves the live server accepts every supported TLS trust
// policy and that pg_stat_ssl reports the expected session state (F-804, V8).
func TestLiveTLSModes(t *testing.T) {
	dsn := os.Getenv("KINGBASE_TEST_DSN")
	if dsn == "" {
		t.Fatal("KINGBASE_TEST_DSN must be set for -tags live")
	}
	cfg, err := kingbase.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	root := liveTLSRootCert(t, cfg)
	for _, tc := range []struct {
		name    string
		mode    kingbase.SSLMode
		root    string
		wantSSL bool
	}{
		{"require without root", kingbase.SSLRequire, "", true},
		{"require with root", kingbase.SSLRequire, root, true},
		{"verify-ca with root", kingbase.SSLVerifyCA, root, true},
		{"verify-full with root", kingbase.SSLVerifyFull, root, true},
		{"disable stays plaintext", kingbase.SSLDisable, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := liveTLSSessionActive(t, liveTLSDSN(t, cfg, tc.mode, tc.root))
			if active != tc.wantSSL {
				t.Fatalf("pg_stat_ssl.ssl = %t with sslmode=%s, want %t", active, tc.mode, tc.wantSSL)
			}
			t.Logf("sslmode=%s pg_stat_ssl.ssl=%t", tc.mode, active)
		})
	}

	t.Run("client certificate material", func(t *testing.T) {
		certPath, keyPath := liveClientCertificate(t)
		dsn := liveTLSDSN(t, cfg, kingbase.SSLVerifyFull, root,
			"sslcert="+liveQuoted(certPath),
			"sslkey="+liveQuoted(keyPath))
		active := liveTLSSessionActive(t, dsn)
		if !active {
			t.Fatal("pg_stat_ssl.ssl = false with client certificate material")
		}
	})
}

// liveWrongCA writes a self-signed CA that the live server certificate cannot
// chain to.
func liveWrongCA(t *testing.T) string {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate wrong CA key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kingbase-live-wrong-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatalf("create wrong CA: %v", err)
	}
	path := filepath.Join(t.TempDir(), "wrong-ca.crt")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write wrong CA: %v", err)
	}
	return path
}

// liveClientCertificate writes a self-signed client certificate/key pair with
// the restricted private-key mode the driver expects on POSIX.
func liveClientCertificate(t *testing.T) (string, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "kingbase-live-client"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatalf("create client certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.crt")
	keyPath := filepath.Join(dir, "client.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatalf("write client certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	return certPath, keyPath
}

// TestLiveTLSRejectsBadTrust proves a configured trust policy fails closed:
// missing root material and an untrusted CA never publish a session (F-804).
func TestLiveTLSRejectsBadTrust(t *testing.T) {
	dsn := os.Getenv("KINGBASE_TEST_DSN")
	if dsn == "" {
		t.Fatal("KINGBASE_TEST_DSN must be set for -tags live")
	}
	cfg, err := kingbase.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	t.Run("verify-ca requires root", func(t *testing.T) {
		db, err := sql.Open("kingbase", liveTLSDSN(t, cfg, kingbase.SSLVerifyCA, ""))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = db.Close() }()
		err = db.PingContext(ctx)
		if err == nil || !strings.Contains(err.Error(), "requires sslrootcert") {
			t.Fatalf("Ping without root = %v, want the missing-root rejection", err)
		}
	})

	wrongCA := liveWrongCA(t)
	for _, mode := range []kingbase.SSLMode{kingbase.SSLRequire, kingbase.SSLVerifyCA, kingbase.SSLVerifyFull} {
		t.Run(mode.String()+" rejects wrong CA", func(t *testing.T) {
			db, err := sql.Open("kingbase", liveTLSDSN(t, cfg, mode, wrongCA))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = db.Close() }()
			err = db.PingContext(ctx)
			if err == nil {
				t.Fatalf("Ping with an untrusted CA succeeded under sslmode=%s", mode)
			}
			t.Logf("sslmode=%s wrong-CA rejection: %v", mode, err)
		})
	}
}
