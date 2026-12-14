//go:build live

package live_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveMySQLLongtextFamily proves the MySQL-mode longtext/mediumtext/
// tinytext family decodes as string through the validated domain link, in both
// the direct and the prepared result format.
func TestLiveMySQLLongtextFamily(t *testing.T) {
	_, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModeMySQL {
		t.Skipf("longtext family probe applies to mysql mode, running %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, typ := range []string{"longtext", "mediumtext", "tinytext"} {
		query := "SELECT cast('longtext-value' AS " + typ + ")"
		var direct string
		if err := conn.QueryRowContext(ctx, query).Scan(&direct); err != nil {
			t.Fatalf("%s direct scan: %v", typ, err)
		}
		if direct != "longtext-value" {
			t.Errorf("%s direct = %q, want longtext-value", typ, direct)
		}
		stmt, err := conn.PrepareContext(ctx, query)
		if err != nil {
			t.Fatalf("%s prepare: %v", typ, err)
		}
		var prepared string
		err = stmt.QueryRowContext(ctx).Scan(&prepared)
		_ = stmt.Close()
		if err != nil {
			t.Fatalf("%s prepared scan: %v", typ, err)
		}
		if prepared != direct {
			t.Errorf("%s prepared = %q, direct = %q", typ, prepared, direct)
		}
	}
	var blob []byte
	if err := conn.QueryRowContext(ctx, "SELECT cast('blob-value' AS blob)").Scan(&blob); err != nil {
		t.Fatalf("blob scan: %v", err)
	}
	if string(blob) != "blob-value" {
		t.Errorf("blob = %q, want blob-value", blob)
	}
}

// TestLiveSQLServerRowversionIsOpaque proves the SQL Server-compatible
// rowversion (the type its timestamp identity resolves to) has no typed codec:
// a typed binary COPY refuses it at prepare instead of inventing a timestamp.
func TestLiveSQLServerRowversionIsOpaque(t *testing.T) {
	db, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModeSQLServer {
		t.Skipf("rowversion probe applies to sqlserver mode, running %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tableName := fmt.Sprintf("live_rv_%d", time.Now().UnixNano())
	table := kingbase.QuoteIdentifier(tableName)
	created := false
	for _, columnType := range []string{"rowversion", "timestamp"} {
		if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table+" (id int, rv "+columnType+")"); err == nil {
			created = true
			break
		}
	}
	if !created {
		t.Skipf("sqlserver mode cannot create a rowversion column")
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	}()
	if _, err := conn.ExecContext(ctx, "INSERT INTO "+table+" (id) VALUES (1)"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	var raw []byte
	if err := conn.QueryRowContext(ctx, "SELECT rv FROM "+table).Scan(&raw); err != nil {
		t.Fatalf("rowversion scan: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, kingbase.CopyInBinary(tableName, "id", "rv"))
	if err == nil {
		_ = stmt.Close()
		t.Fatal("typed binary COPY accepted a rowversion column")
	}
	if !strings.Contains(err.Error(), "no binary encoder") {
		t.Fatalf("prepare error = %v, want the no-encoder refusal", err)
	}
}

// TestLiveCheckoutResetRestoresSessionState proves a SET that survives a
// transaction is reset before the connection reaches the next pooled user.
func TestLiveCheckoutResetRestoresSessionState(t *testing.T) {
	_, _, meta := liveDB(t)
	db, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "SET search_path TO pg_catalog"); err != nil {
		t.Skipf("%s does not accept SET search_path: %v", meta.Mode, err)
	}
	var path string
	if err := db.QueryRowContext(ctx, "SHOW search_path").Scan(&path); err != nil {
		t.Fatalf("SHOW search_path: %v", err)
	}
	if strings.Contains(strings.ToLower(path), "pg_catalog") {
		t.Errorf("search_path = %q after checkout, want the session baseline", path)
	}
}
