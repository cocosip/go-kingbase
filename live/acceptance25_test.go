//go:build live

package live_test

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveTargetSessionAttrs proves the read-write target policy is satisfied
// by the live primary and that a read-only request is refused instead of being
// silently accepted on a read-write session (F-106). A successful read-only
// selection needs a replica/standby deployment and stays offline-proven.
func TestLiveTargetSessionAttrs(t *testing.T) {
	base := os.Getenv("KINGBASE_TEST_DSN")
	if base == "" {
		t.Fatal("KINGBASE_TEST_DSN must be set for -tags live")
	}
	cfg, err := kingbase.ParseConfig(base)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	targetDSN := func(attrs string) string {
		fields := []string{
			"host=" + liveQuoted(cfg.Host),
			"port=" + strconv.Itoa(cfg.Port),
			"user=" + liveQuoted(cfg.User),
			"password=" + liveQuoted(cfg.Password),
			"dbname=" + liveQuoted(cfg.Database),
			"sslmode=" + cfg.SSLMode.String(),
			"target_session_attrs=" + attrs,
		}
		fields = append(fields, liveTLSParams(cfg)...)
		return strings.Join(fields, " ")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	writeDB, err := sql.Open("kingbase", targetDSN("read-write"))
	if err != nil {
		t.Fatalf("Open read-write: %v", err)
	}
	defer func() { _ = writeDB.Close() }()
	if err := writeDB.PingContext(ctx); err != nil {
		t.Fatalf("read-write target rejected the primary: %v", err)
	}
	var report string
	if err := writeDB.QueryRowContext(ctx, "SHOW transaction_read_only").Scan(&report); err != nil {
		t.Fatalf("SHOW transaction_read_only: %v", err)
	}
	if !strings.EqualFold(strings.TrimSpace(report), "off") {
		t.Fatalf("transaction_read_only = %q, want off on the primary", report)
	}

	readDB, err := sql.Open("kingbase", targetDSN("read-only"))
	if err != nil {
		t.Fatalf("Open read-only: %v", err)
	}
	defer func() { _ = readDB.Close() }()
	err = readDB.PingContext(ctx)
	if err == nil || !strings.Contains(err.Error(), "target_session_attrs=read-only is not satisfied") {
		t.Fatalf("read-only target on the primary = %v, want the mismatch rejection", err)
	}
	t.Logf("read-write target satisfied on the primary; read-only rejected: %v", err)
}
