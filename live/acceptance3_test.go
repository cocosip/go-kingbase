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
	"testing"
	"time"

	"github.com/cocosip/go-kingbase"
)

// TestLiveByteaTextParameter proves a []byte argument reaches every binary
// column shape without a cast and without binary parameters: text-safe bytes
// keep the text format, and a NUL or invalid UTF-8 payload switches to the
// binary parameter format, which each mode's binary type accepts as its raw
// bytes.
func TestLiveByteaTextParameter(t *testing.T) {
	_, conn, meta := liveDB(t)
	types := []string{"bytea"}
	switch meta.Mode {
	case kingbase.ModeOracle:
		types = append(types, "blob")
	case kingbase.ModeMySQL:
		types = append(types, "blob", "varbinary(100)")
	case kingbase.ModeSQLServer:
		types = append(types, "varbinary(100)")
	}
	large := make([]byte, 1<<20)
	for i := range large {
		large[i] = byte(i*31 + 7)
	}
	for _, columnType := range types {
		t.Run(columnType, func(t *testing.T) {
			liveByteaPayloads(t, conn, columnType, large)
		})
	}
}

// liveByteaPayloads runs the payload matrix against one column type.
func liveByteaPayloads(t *testing.T, conn *sql.Conn, columnType string, large []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	table := kingbase.QuoteIdentifier("live_bytea_text_" + strconv.FormatInt(time.Now().UnixNano(), 10))
	if _, err := conn.ExecContext(ctx, "CREATE TABLE "+table+" (id int primary key, val "+columnType+")"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = conn.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	})

	payloads := [][]byte{{}, {0x00}, {0xff, 0xfe}}
	if !strings.Contains(columnType, "(") {
		// Only an unbounded type takes the megabyte payload.
		payloads = append(payloads, large)
	}
	for i, payload := range payloads {
		if _, err := conn.ExecContext(ctx, "INSERT INTO "+table+" (id, val) VALUES ($1, $2)", int64(i), payload); err != nil {
			t.Fatalf("INSERT payload %d (%d bytes): %v", i, len(payload), err)
		}
		var got []byte
		if err := conn.QueryRowContext(ctx, "SELECT val FROM "+table+" WHERE id = $1", int64(i)).Scan(&got); err != nil {
			t.Fatalf("SELECT payload %d: %v", i, err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("payload %d round trip = %s, want %s", i, summarizeBytes(got), summarizeBytes(payload))
		}
	}

	// The prepared path resolves the same target from ParameterDescription.
	prepared, err := conn.PrepareContext(ctx, "INSERT INTO "+table+" (id, val) VALUES ($1, $2)")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = prepared.Close() }()
	if _, err := prepared.ExecContext(ctx, int64(100), []byte{0x00, 0x7f}); err != nil {
		t.Fatalf("prepared INSERT: %v", err)
	}
	var preparedBlob []byte
	if err := conn.QueryRowContext(ctx, "SELECT val FROM "+table+" WHERE id = 100").Scan(&preparedBlob); err != nil {
		t.Fatalf("prepared SELECT: %v", err)
	}
	if !bytes.Equal(preparedBlob, []byte{0x00, 0x7f}) {
		t.Errorf("prepared round trip = %x, want 007f", preparedBlob)
	}

	// A string argument stays text: the same column keeps the literal bytes.
	if _, err := conn.ExecContext(ctx, "UPDATE "+table+" SET val = $1 WHERE id = 0", "plain"); err != nil {
		t.Fatalf("UPDATE string: %v", err)
	}
	var text []byte
	if err := conn.QueryRowContext(ctx, "SELECT val FROM "+table+" WHERE id = 0").Scan(&text); err != nil {
		t.Fatalf("SELECT string: %v", err)
	}
	if string(text) != "plain" {
		t.Errorf("string parameter stored %q, want plain", text)
	}
}

// summarizeBytes keeps a failure message readable for a megabyte payload.
func summarizeBytes(raw []byte) string {
	const limit = 32
	if len(raw) <= limit {
		return fmt.Sprintf("%x (%d bytes)", raw, len(raw))
	}
	return fmt.Sprintf("%x... (%d bytes)", raw[:limit], len(raw))
}

func TestLiveGeneratedID(t *testing.T) {
	_, _, meta := liveDB(t)
	if meta.Mode != kingbase.ModePG {
		t.Skip("generated-ID capture is scoped to the PG profile")
	}
	generatedDB, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN")+" get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Open generated-ID config: %v", err)
	}
	defer func() { _ = generatedDB.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	generatedConn, err := generatedDB.Conn(ctx)
	if err != nil {
		t.Fatalf("generated-ID Conn: %v", err)
	}
	defer func() { _ = generatedConn.Close() }()
	if _, err := generatedConn.ExecContext(ctx, "CREATE TEMP TABLE live_serial (id serial PRIMARY KEY, name text)"); err != nil {
		t.Fatalf("CREATE TEMP TABLE: %v", err)
	}
	result, err := generatedConn.ExecContext(ctx, "INSERT INTO live_serial (name) VALUES ($1)", "alpha")
	if err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if id != 1 {
		t.Errorf("LastInsertId = %d, want 1", id)
	}
}

func TestLiveBinaryParameters(t *testing.T) {
	generatedDB, err := sql.Open("kingbase", os.Getenv("KINGBASE_TEST_DSN")+" binary_parameters=yes")
	if err != nil {
		t.Fatalf("Open binary config: %v", err)
	}
	defer func() { _ = generatedDB.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := generatedDB.Conn(ctx)
	if err != nil {
		t.Fatalf("binary Conn: %v", err)
	}
	defer func() { _ = conn.Close() }()
	statement, err := conn.PrepareContext(ctx, `SELECT $1::pg_catalog.bytea, $2::pg_catalog.int4, $3::pg_catalog.timestamp`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = statement.Close() }()
	var blob []byte
	var number int64
	var moment time.Time
	want := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := statement.QueryRowContext(ctx, []byte{0, 1, 2}, int64(9), want).Scan(&blob, &number, &moment); err != nil {
		t.Fatalf("binary parameter scan: %v", err)
	}
	if len(blob) != 3 || blob[2] != 2 || number != 9 || !moment.Equal(want) {
		t.Errorf("binary parameter values = %v/%d/%s", blob, number, moment)
	}
}

func TestLiveArraysAndBinaryPrepared(t *testing.T) {
	_, conn, meta := liveDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if meta.Mode != kingbase.ModeSQLServer {
		var array kingbase.Array[int64]
		if err := conn.QueryRowContext(ctx, `SELECT ARRAY[1,2,3]::pg_catalog.int4[]`).Scan(&array); err != nil {
			t.Fatalf("array scan: %v", err)
		}
		if !array.Valid || len(array.Elements) != 3 || array.Elements[0] != 1 || array.Elements[2] != 3 {
			t.Errorf("array = %+v", array)
		}
	} else {
		// The documented SQLServer-mode limitation is measured here instead of
		// asserted by a comment: the probe must be a server rejection, and a
		// listener that starts accepting the literal must satisfy the values.
		var array kingbase.Array[int64]
		err := conn.QueryRowContext(ctx, `SELECT ARRAY[1,2,3]::pg_catalog.int4[]`).Scan(&array)
		var serverErr *kingbase.Error
		switch {
		case errors.As(err, &serverErr):
			t.Logf("SQLServer-mode listener rejects the PG ARRAY[] literal: %v", serverErr)
		case err == nil:
			if !array.Valid || len(array.Elements) != 3 || array.Elements[0] != 1 || array.Elements[2] != 3 {
				t.Errorf("SQLServer-mode array = %+v, want the ARRAY[1,2,3] values", array)
			}
		default:
			t.Fatalf("SQLServer-mode array probe = %v, want a server error or a decoded array", err)
		}
	}
	statement, err := conn.PrepareContext(ctx, `SELECT $1::pg_catalog.int4, $2::pg_catalog.text, $3::pg_catalog.bytea`)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer func() { _ = statement.Close() }()
	var number int64
	var text string
	var blob []byte
	if err := statement.QueryRowContext(ctx, int64(9), "payload", []byte("abc")).Scan(&number, &text, &blob); err != nil {
		t.Fatalf("binary prepared scan: %v", err)
	}
	if number != 9 || text != "payload" || string(blob) != "abc" {
		t.Errorf("binary prepared values = %d/%q/%v", number, text, blob)
	}
}
