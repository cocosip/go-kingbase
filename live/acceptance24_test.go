//go:build live

package live_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveCopyInServerErrorKeepsTransaction proves the server-detected COPY
// error keeps the synchronized session, so the caller can roll back and reuse
// the same pinned connection.
func TestLiveCopyInServerErrorKeepsTransaction(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tableName := "live_bad_copy_" + liveSuffix()
	table := kingbase.QuoteIdentifier(tableName)
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE "+table+" (id int PRIMARY KEY)"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("CREATE TEMP TABLE: %v", err)
	}
	statement, err := tx.PrepareContext(ctx, kingbase.CopyIn(tableName, "id"))
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("Prepare COPY: %v", err)
	}
	_, copyErr := statement.ExecContext(ctx, "1")
	if copyErr == nil {
		_, copyErr = statement.ExecContext(ctx, "1")
	}
	if copyErr == nil {
		_, copyErr = statement.ExecContext(ctx)
	}
	if copyErr == nil {
		copyErr = statement.Close()
	} else {
		_ = statement.Close()
	}
	if copyErr == nil {
		_ = tx.Rollback()
		t.Fatal("a COPY with a duplicate primary key succeeded")
	}
	var serverErr *kingbase.Error
	if !errors.As(copyErr, &serverErr) || serverErr.Code == "" {
		_ = tx.Rollback()
		t.Fatalf("COPY error = %T %v, want a definite server error", copyErr, copyErr)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after the COPY error: %v", err)
	}
	var one int64
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("connection after the COPY rollback = %d, %v; want 1", one, err)
	}
}

// TestLiveIntervalStyleDirectPreparedParity proves a direct and a prepared
// interval query return the exact same spelling in the mode's effective
// IntervalStyle.
func TestLiveIntervalStyleDirectPreparedParity(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	query := "SELECT CAST('1 day 02:03:04' AS interval)"
	var direct string
	if err := conn.QueryRowContext(ctx, query).Scan(&direct); err != nil {
		t.Fatalf("direct interval query: %v", err)
	}
	statement, err := conn.PrepareContext(ctx, query)
	if err != nil {
		t.Fatalf("Prepare interval query: %v", err)
	}
	defer func() { _ = statement.Close() }()
	var prepared string
	if err := statement.QueryRowContext(ctx).Scan(&prepared); err != nil {
		t.Fatalf("prepared interval query: %v", err)
	}
	if direct != prepared {
		t.Errorf("interval spelling differs: direct %q, prepared %q", direct, prepared)
	}
}

// TestLivePreparedRepreparesAfterDeallocateAll proves a cached prepared handle
// re-parses itself after the caller removes all server-side statements.
func TestLivePreparedRepreparesAfterDeallocateAll(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	statement, err := conn.PrepareContext(ctx, "SELECT 1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	defer func() { _ = statement.Close() }()
	var one int64
	if err := statement.QueryRowContext(ctx).Scan(&one); err != nil || one != 1 {
		t.Fatalf("initial prepared query = %d, %v; want 1", one, err)
	}
	if _, err := conn.ExecContext(ctx, "DEALLOCATE ALL"); err != nil {
		t.Fatalf("DEALLOCATE ALL: %v", err)
	}
	one = 0
	if err := statement.QueryRowContext(ctx).Scan(&one); err != nil || one != 1 {
		t.Fatalf("prepared query after DEALLOCATE ALL = %d, %v; want 1", one, err)
	}
}

// TestLiveCommitRolledBackTransactionReportsError proves COMMIT inside an
// aborted transaction reports the server's ROLLBACK completion instead of
// success.
func TestLiveCommitRolledBackTransactionReportsError(t *testing.T) {
	_, conn, meta := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if meta.Mode == kingbase.ModeSQLServer {
		t.Skip("SQL Server mode keeps the transaction active after a statement error; COMMIT does not return a ROLLBACK completion")
	}
	table := kingbase.QuoteIdentifier("live_aborted_tx_" + liveSuffix())
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE "+table+" (id int PRIMARY KEY)"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("CREATE TEMP TABLE: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+" (id) VALUES (1)"); err != nil {
		_ = tx.Rollback()
		t.Fatalf("first INSERT: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+table+" (id) VALUES (1)"); err == nil {
		_ = tx.Rollback()
		t.Fatal("duplicate primary key was accepted")
	}
	err = tx.Commit()
	if !errors.Is(err, kingbase.ErrTransactionRolledBack) {
		t.Fatalf("Commit after the failed statement = %T %v, want ErrTransactionRolledBack", err, err)
	}
	var one int64
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatalf("connection after the rolled-back COMMIT = %d, %v; want 1", one, err)
	}
}
