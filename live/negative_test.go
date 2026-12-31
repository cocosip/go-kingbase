//go:build live

package live_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// liveQuoted renders one DSN value the way the key=value parser accepts it.
func liveQuoted(value string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), "'", `\'`) + "'"
}

// liveTLSParams returns the trust-material parameters of the configured
// deployment (including the live root-cert override) so derived test DSNs keep
// the same TLS policy instead of silently dropping the CA.
func liveTLSParams(cfg *kingbase.Config) []string {
	if cfg.SSLMode == kingbase.SSLDisable {
		return nil
	}
	var params []string
	if root := liveTLSRootCertOptional(cfg); root != "" {
		params = append(params, "sslrootcert="+liveQuoted(root))
	}
	if cfg.SSLCert != "" {
		params = append(params, "sslcert="+liveQuoted(cfg.SSLCert))
	}
	if cfg.SSLKey != "" {
		params = append(params, "sslkey="+liveQuoted(cfg.SSLKey))
	}
	return params
}

// TestLiveWrongPasswordRejected proves a bad credential is a definite server
// rejection: no session is published, the failure is not a transport error, and
// a server error keeps its SQLSTATE through the startup path.
func TestLiveWrongPasswordRejected(t *testing.T) {
	cfg, err := kingbase.ParseConfig(os.Getenv("KINGBASE_TEST_DSN"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	fields := []string{
		"host=" + liveQuoted(cfg.Host),
		"port=" + strconv.Itoa(cfg.Port),
		"user=" + liveQuoted(cfg.User),
		"password=" + liveQuoted("definitely-not-the-password"),
		"dbname=" + liveQuoted(cfg.Database),
		"sslmode=" + cfg.SSLMode.String(),
	}
	fields = append(fields, liveTLSParams(cfg)...)
	fields = append(fields, "connect_timeout=15")
	dsn := strings.Join(fields, " ")
	db, err := sql.Open("kingbase", dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = db.PingContext(ctx)
	if err == nil {
		t.Fatal("a wrong password opened a session")
	}
	if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
		t.Fatalf("the probe failed before authentication: %v", err)
	}
	var serverErr *kingbase.Error
	if !errors.As(err, &serverErr) {
		t.Fatalf("wrong-password rejection = %T %v, want a definite *kingbase.Error", err, err)
	}
	var uncertainErr *kingbase.UncertainError
	if errors.As(err, &uncertainErr) {
		t.Fatalf("wrong-password rejection is execution-uncertain: %v", err)
	}
	if serverErr.Code != "28P01" {
		t.Fatalf("wrong-password SQLSTATE = %q, want 28P01", serverErr.Code)
	}
	t.Logf("wrong-password rejection: SQLSTATE %q: %s", serverErr.Code, serverErr.Message)
}

// TestLiveBackendTerminationRecovery proves that a server-side backend kill is
// reported, never silently replayed, and that a fresh connection still works.
func TestLiveBackendTerminationRecovery(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var pid int64
	if err := conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Skipf("pg_backend_pid is unavailable in this mode: %v", err)
	}
	_, admin, _ := liveDB(t)
	var terminated bool
	if err := admin.QueryRowContext(ctx, "SELECT pg_terminate_backend($1)", pid).Scan(&terminated); err != nil {
		t.Skipf("pg_terminate_backend is unavailable in this mode: %v", err)
	}
	if !terminated {
		t.Skip("the role may not terminate its own backend")
	}
	var one int64
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err == nil {
		t.Fatalf("a query on a terminated backend returned %d", one)
	}
	_, fresh, _ := liveDB(t)
	if err := fresh.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("query after the termination = %d, %v; want 1 on a fresh connection", one, err)
	}
}

// TestLiveLargePayloadRoundTrip proves that values above the framing and COPY
// buffer sizes survive parameter round trips and a COPY batch that flushes many
// times.
func TestLiveLargePayloadRoundTrip(t *testing.T) {
	// This probe exercises the binary parameter path the DSN opts into; the
	// text path is covered by TestLiveByteaTextParameter, which sends the same
	// NUL-bearing blob without binary parameters.
	db, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN")+" binary_parameters=yes")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	tableName := "live_large_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	table := kingbase.QuoteIdentifier(tableName)
	if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table+" (id int, body text, blob bytea)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = conn.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	})

	body := strings.Repeat("large-payload-", 1<<17)
	blob := make([]byte, 1<<20)
	for i := range blob {
		blob[i] = byte(i)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO "+table+" (id, body, blob) VALUES ($1, $2, $3::pg_catalog.bytea)", int64(1), body, blob); err != nil {
		t.Fatalf("large INSERT: %v", err)
	}
	var readBody string
	var readBlob []byte
	if err := conn.QueryRowContext(ctx, "SELECT body, blob FROM "+table+" WHERE id = 1").Scan(&readBody, &readBlob); err != nil {
		t.Fatalf("large SELECT: %v", err)
	}
	if readBody != body {
		t.Errorf("body round trip = %d bytes, want %d", len(readBody), len(body))
	}
	if !bytes.Equal(readBlob, blob) {
		t.Errorf("blob round trip = %d bytes, want %d", len(readBlob), len(blob))
	}

	// A COPY batch beyond copyBufferSize must flush repeatedly and still import
	// every row with its value intact.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	statement, err := tx.PrepareContext(ctx, kingbase.CopyIn(tableName, "id", "body"))
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("Prepare COPY: %v", err)
	}
	const copied = 20
	copiedBody := strings.Repeat("x", 128<<10)
	for row := 0; row < copied; row++ {
		if _, err := statement.ExecContext(ctx, int64(100+row), copiedBody); err != nil {
			_ = statement.Close()
			_ = tx.Rollback()
			t.Fatalf("COPY row %d: %v", row, err)
		}
	}
	if _, err := statement.ExecContext(ctx); err != nil {
		_ = statement.Close()
		_ = tx.Rollback()
		t.Fatalf("COPY finish: %v", err)
	}
	if err := statement.Close(); err != nil {
		_ = tx.Rollback()
		t.Fatalf("COPY close: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("COPY commit: %v", err)
	}
	var total int64
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&total); err != nil {
		t.Fatalf("count after COPY: %v", err)
	}
	if total != copied+1 {
		t.Errorf("rows after COPY = %d, want %d", total, copied+1)
	}
	var copiedLength int64
	if err := conn.QueryRowContext(ctx, "SELECT length(body) FROM "+table+" WHERE id = 119").Scan(&copiedLength); err != nil {
		t.Fatalf("copied length: %v", err)
	}
	if copiedLength != int64(len(copiedBody)) {
		t.Errorf("copied body length = %d, want %d", copiedLength, len(copiedBody))
	}
}

// TestLiveManyParameters proves a wide bind stays correct: the planner, the
// parameter count and the server all see the same 200 values.
func TestLiveManyParameters(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const count = 200
	placeholders := make([]string, count)
	args := make([]any, count)
	var want int64
	for i := 1; i <= count; i++ {
		placeholders[i-1] = fmt.Sprintf("$%d::pg_catalog.int4", i)
		args[i-1] = int64(i)
		want += int64(i)
	}
	var got int64
	if err := conn.QueryRowContext(ctx, "SELECT "+strings.Join(placeholders, " + "), args...).Scan(&got); err != nil {
		t.Fatalf("wide bind: %v", err)
	}
	if got != want {
		t.Errorf("wide bind = %d, want %d", got, want)
	}
}

// TestLiveUnicodeIdentifiers proves a quoted multibyte identifier reaches the
// server unchanged and a multibyte value round-trips exactly.
func TestLiveUnicodeIdentifiers(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	name := "live_表_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	quoted := kingbase.QuoteIdentifier(name)
	if _, err := conn.ExecContext(ctx, "CREATE TABLE "+quoted+" (id int, name text)"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = conn.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+quoted)
	})
	const value = "中文 🎉 café"
	if _, err := conn.ExecContext(ctx, "INSERT INTO "+quoted+" (id, name) VALUES ($1, $2)", int64(1), value); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	var got string
	if err := conn.QueryRowContext(ctx, "SELECT name FROM "+quoted+" WHERE id = 1").Scan(&got); err != nil {
		t.Fatalf("SELECT: %v", err)
	}
	if got != value {
		t.Errorf("unicode value = %q, want %q", got, value)
	}
}

// TestLivePoolConcurrency proves a small pool survives concurrent query traffic
// without cross-talk; run the live suite with -race to cover the client side.
func TestLivePoolConcurrency(t *testing.T) {
	db, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const workers, iterations = 8, 20
	var wait sync.WaitGroup
	failures := make(chan error, workers)
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for i := 0; i < iterations; i++ {
				want := int64(worker*iterations + i)
				var got int64
				if err := db.QueryRowContext(ctx, "SELECT $1::pg_catalog.int4", want).Scan(&got); err != nil {
					failures <- fmt.Errorf("worker %d query %d: %w", worker, i, err)
					return
				}
				if got != want {
					failures <- fmt.Errorf("worker %d query %d = %d, want %d", worker, i, got, want)
					return
				}
			}
		}(worker)
	}
	wait.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
}
