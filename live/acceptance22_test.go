//go:build live

package live_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveGeneratedIDInEveryMode proves the catalog-resolved RETURNING capture
// on whichever mode the profile runs: the reported ID must equal the row the
// INSERT stored, not a connection-scoped value the mode may never set.
func TestLiveGeneratedIDInEveryMode(t *testing.T) {
	db, conn, meta := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tableName := fmt.Sprintf("live_gen_%d", time.Now().UnixNano())
	table := kingbase.QuoteIdentifier(tableName)
	if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table+" (id serial PRIMARY KEY, name varchar(20))"); err != nil {
		t.Skipf("%s cannot create the generated-ID probe table: %v", meta.Mode, err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	}()

	idDB, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN")+" get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Open with generated IDs: %v", err)
	}
	defer func() { _ = idDB.Close() }()
	const name = "captured"
	result, err := idDB.ExecContext(ctx, "INSERT INTO "+table+" (name) VALUES ('"+name+"')")
	if err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id <= 0 {
		t.Fatalf("LastInsertId = %d, want a positive generated value", id)
	}
	var stored int64
	if err := conn.QueryRowContext(ctx, "SELECT id FROM "+table+" WHERE name = $1", name).Scan(&stored); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if stored != id {
		t.Errorf("LastInsertId = %d, stored row id = %d", id, stored)
	}
}

// TestLiveTimestamptzLastValidInstant proves the last in-range instant
// round-trips through an east-of-UTC session, which renders it with a
// year-10000 local date.
func TestLiveTimestamptzLastValidInstant(t *testing.T) {
	_, conn, _ := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := conn.ExecContext(ctx, "SET TimeZone = 'Asia/Shanghai'"); err != nil {
		t.Skipf("the deployment rejects SET TimeZone = 'Asia/Shanghai': %v", err)
	}
	for _, testCase := range []struct {
		expression string
		want       time.Time
	}{
		{
			"'9999-12-31 23:59:59.999999+00'::pg_catalog.timestamptz",
			time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC),
		},
		{
			"'9999-12-31 23:59:59+00'::pg_catalog.timestamptz",
			time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		},
	} {
		var moment time.Time
		if err := conn.QueryRowContext(ctx, "SELECT "+testCase.expression).Scan(&moment); err != nil {
			t.Fatalf("%s: %v", testCase.expression, err)
		}
		if got := moment.UTC(); !got.Equal(testCase.want) {
			t.Errorf("%s = %v, want %v", testCase.expression, got, testCase.want)
		}
	}
}
