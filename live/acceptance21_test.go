//go:build live

package live_test

import (
	"context"

	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveBatchQueryKeepsResultSet proves a simple-query batch whose first
// statement returns no columns still yields the later statement's rows.
func TestLiveBatchQueryKeepsResultSet(t *testing.T) {
	_, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModePG {
		t.Skipf("batch statement batching is scoped to the PG profile, mode is %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := conn.QueryContext(ctx, "SET search_path = pg_catalog; SELECT 1::pg_catalog.int4 AS one")
	if err != nil {
		t.Fatalf("QueryContext(batch): %v", err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	if len(columns) != 1 {
		t.Fatalf("Columns() = %v, want the second statement's single column", columns)
	}
	if !rows.Next() {
		t.Fatalf("Next = false with err %v, want the second statement's row", rows.Err())
	}
	var one int64
	if err := rows.Scan(&one); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if one != 1 {
		t.Errorf("value = %d, want 1", one)
	}
	if rows.Next() {
		t.Error("Next returned a second row")
	}
	if err := rows.Err(); err != nil {
		t.Errorf("rows.Err = %v", err)
	}
}

// TestLiveCopyInCSVFormatKeepsValues proves a COPY whose format is spelled as a
// quoted option value forwards the caller's CSV rows verbatim instead of adding
// text row framing.
func TestLiveCopyInCSVFormatKeepsValues(t *testing.T) {
	_, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModePG {
		t.Skipf("COPY CSV framing is scoped to the PG profile, mode is %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "CREATE TEMPORARY TABLE live_copy_csv (a pg_catalog.varchar, b pg_catalog.varchar)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	statement := `COPY "live_copy_csv" ("a", "b") FROM STDIN WITH (FORMAT 'csv')`
	prepared, err := tx.PrepareContext(ctx, statement)
	if err != nil {
		t.Fatalf("PrepareContext(%q): %v", statement, err)
	}
	defer func() { _ = prepared.Close() }()
	if _, err := prepared.ExecContext(ctx, "1,\"x,y\"\n"); err != nil {
		t.Fatalf("ExecContext(csv row): %v", err)
	}
	if _, err := prepared.ExecContext(ctx); err != nil {
		t.Fatalf("ExecContext(finish): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	var a, b string
	if err := conn.QueryRowContext(ctx, `SELECT "a", "b" FROM "live_copy_csv"`).Scan(&a, &b); err != nil {
		t.Fatalf("select imported row: %v", err)
	}
	if a != "1" || b != "x,y" {
		t.Errorf("imported row = %q, %q, want 1, x,y", a, b)
	}
}

// TestLiveCopyInTextRejectsByteValue proves a []byte row value is refused and the
// server imports nothing, instead of the bytes reaching the server as text.
func TestLiveCopyInTextRejectsByteValue(t *testing.T) {
	_, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModePG {
		t.Skipf("COPY text framing is scoped to the PG profile, mode is %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "CREATE TEMPORARY TABLE live_copy_bytes (a pg_catalog.text)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	prepared, err := tx.PrepareContext(ctx, kingbase.CopyIn("live_copy_bytes", "a"))
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	if _, err := prepared.ExecContext(ctx, []byte(`\x41`)); err == nil ||
		!strings.Contains(err.Error(), "[]byte") {
		t.Fatalf("ExecContext([]byte) error = %v, want the []byte rejection", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	var count int64
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM "live_copy_bytes"`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("imported %d rows after a rejected value, want 0", count)
	}
}

// TestLiveDateParameterKeepsCalendarDay proves a time.Time bound to a verified
// date target is sent as its own calendar day, which is the day the binary layout
// would encode, rather than one the server recomputes in the session zone.
func TestLiveDateParameterKeepsCalendarDay(t *testing.T) {
	_, conn, meta := liveDB(t)
	if meta.Mode != kingbase.ModePG {
		t.Skipf("date parameter spelling is scoped to the PG profile, mode is %s", meta.Mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "SET TIME ZONE 'Asia/Shanghai'"); err != nil {
		t.Fatalf("set session time zone: %v", err)
	}
	// 20:00 UTC is the next calendar day in the session zone, so a
	// zone-qualified spelling would truncate to 2024-01-02.
	moment := time.Date(2024, 1, 1, 20, 0, 0, 0, time.UTC)
	var got string
	if err := conn.QueryRowContext(ctx, "SELECT $1::pg_catalog.date::pg_catalog.text", moment).Scan(&got); err != nil {
		t.Fatalf("query date parameter: %v", err)
	}
	if got != "2024-01-01" {
		t.Errorf("date parameter = %q, want the value's own calendar day 2024-01-01", got)
	}
}
