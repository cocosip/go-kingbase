package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// TestQueryBatchKeepsLaterResultSet proves a simple-query batch whose first
// statement returns no columns still yields the later statement's rows instead of
// an empty result.
func TestQueryBatchKeepsLaterResultSet(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("SET"); err != nil {
			peer.Errorf("CommandComplete(SET): %v", err)
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("1"), []byte(testHello)}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 1"); err != nil {
			peer.Errorf("CommandComplete(SELECT): %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})
	db := sql.OpenDB(newConnector(peerConfig(t, srv, "")))
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SET search_path = public; SELECT id, name FROM t")
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	if len(columns) != 2 {
		t.Fatalf("Columns() = %v, want the second statement's result set", columns)
	}
	if !rows.Next() {
		t.Fatalf("Next = false with err %v, want the interleaved row", rows.Err())
	}
	var id int64
	var name string
	if err := rows.Scan(&id, &name); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if id != 1 || name != testHello {
		t.Errorf("row = %d, %q, want 1, %q", id, name, testHello)
	}
	if rows.Next() {
		t.Error("Next returned a second row")
	}
	if err := rows.Err(); err != nil {
		t.Errorf("rows.Err = %v", err)
	}
}

// TestCommandSentResetsPerCommand proves the uncertainty flag does not leak from
// an earlier command into a later pre-send failure.
func TestCommandSentResetsPerCommand(t *testing.T) {
	c := &conn{commandSent: true}
	_, err := c.ExecContext(context.Background(), "SELECT 1", nil)
	if err == nil {
		t.Fatal("Exec on a connection without a socket succeeded")
	}
	var uncertainErr *UncertainError
	if errors.As(err, &uncertainErr) {
		t.Errorf("error = %v, want a retryable pre-send failure", err)
	}
	if !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("error = %v, want ErrBadConn", err)
	}
}

// TestSetTxStatusRejectsUnknownStatus proves a malformed ReadyForQuery byte is
// rejected instead of being stored as a transaction state.
func TestSetTxStatusRejectsUnknownStatus(t *testing.T) {
	c := &conn{txStatus: wire.StatusIdle}
	if err := c.setTxStatus([]byte{'X'}); err == nil {
		t.Fatal("setTxStatus accepted an unknown status byte")
	}
	if c.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q after a rejected byte, want idle", c.txStatus)
	}
	for _, status := range []byte{wire.StatusIdle, wire.StatusInTransaction, wire.StatusFailedTransaction} {
		if err := c.setTxStatus([]byte{status}); err != nil {
			t.Errorf("setTxStatus(%q): %v", status, err)
		}
	}
}

// TestPreparedQueryRejectsOutArgument proves the prepared path reports the same
// named error as the cached path, instead of failing with an unknown parameter
// type from the encoder.
func TestPreparedQueryRejectsOutArgument(t *testing.T) {
	out, err := newOutArgument(sql.Out{Dest: new(int64)})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	statement := &stmt{conn: &conn{}}
	_, err = statement.QueryContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: out}})
	if !errors.Is(err, errOutThroughQuery) {
		t.Fatalf("prepared QueryContext error = %v, want %v", err, errOutThroughQuery)
	}
}

// TestQueryRejectsOutArgument proves sql.Out is refused by Query instead of
// reaching the parameter encoder.
func TestQueryRejectsOutArgument(t *testing.T) {
	out, err := newOutArgument(sql.Out{Dest: new(int64)})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	c := &conn{}
	_, err = c.QueryContext(context.Background(), "SELECT 1",
		[]driver.NamedValue{{Ordinal: 1, Value: out}})
	if !errors.Is(err, errOutThroughQuery) {
		t.Fatalf("QueryContext error = %v, want %v", err, errOutThroughQuery)
	}
}

func startupOK(peer *testpeer.Conn) bool {
	if _, err := peer.ReadStartup(); err != nil {
		peer.Errorf("ReadStartup: %v", err)
		return false
	}
	if err := peer.StartupOK(nil); err != nil {
		peer.Errorf("StartupOK: %v", err)
		return false
	}
	return true
}

func expectMessage(peer *testpeer.Conn, want wire.MsgType) ([]byte, bool) {
	typ, payload, err := peer.ReadMessage()
	if err != nil {
		peer.Errorf("read message: %v", err)
		return nil, false
	}
	if typ != want {
		peer.Errorf("message %q, want %q", typ, want)
		return nil, false
	}
	return payload, true
}

func waitTerminate(peer *testpeer.Conn) {
	typ, _, err := peer.ReadMessage()
	if err != nil {
		return
	}
	if typ != wire.MsgTerminate {
		peer.Errorf("final message %q, want Terminate", typ)
	}
}

func selectColumns() []wire.ColumnDescription {
	return []wire.ColumnDescription{
		{Name: "id", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
		{Name: testColumnName, TypeOID: 25, TypeLen: -1, TypeMod: -1, Format: 0},
	}
}

// TestQueryAbandonsOpenResult proves a second command finishes the result set the
// caller left open, so its pending ReadyForQuery cannot desynchronize the wire.
func TestQueryAbandonsOpenResult(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		// First statement: one row, then the completion the caller never reads.
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("1"), []byte(testHello)})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		// Second statement: the driver must have drained the first one first.
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("2"), []byte(testAbandoned)})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	first, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("first query: %v", err)
	}
	// The caller abandons the first result without reading or closing it.
	second, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("second query on the same connection: %v", err)
	}
	values := make([]driver.Value, 2)
	if err := second.Next(values); err != nil {
		t.Fatalf("second row: %v", err)
	}
	if values[0] != int64(2) || values[1] != testAbandoned {
		t.Errorf("second row = %v, want 2/%s", values, testAbandoned)
	}
	if err := second.Close(); err != nil {
		t.Fatalf("close second: %v", err)
	}
	_ = first.Close()
}

// drainUntilSync consumes the extended-protocol batch through Sync.
func drainUntilSync(peer *testpeer.Conn) bool {
	for {
		typ, _, err := peer.ReadMessage()
		if err != nil {
			peer.Errorf("read extended batch: %v", err)
			return false
		}
		if typ == wire.MsgSync {
			return true
		}
	}
}

// expectSimpleQuery answers one simple query with tag.
func expectSimpleQuery(peer *testpeer.Conn) bool {
	if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
		return false
	}
	if err := peer.CommandComplete("UPDATE 1"); err != nil {
		peer.Errorf("CommandComplete: %v", err)
		return false
	}
	if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
		peer.Errorf("ReadyForQuery: %v", err)
		return false
	}
	return true
}

func TestQuerySimpleRows(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		sql, err := wire.DecodeQuery(payload)
		if err != nil || sql != "SELECT id, name FROM t" {
			peer.Errorf("query = %q err %v", sql, err)
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("1"), []byte("alice")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("2"), nil}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 2"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		// The second command proves that Close drained the first response.
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("UPDATE 3"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if names := result.Columns(); len(names) != 2 || names[0] != "id" || names[1] != testColumnName {
		t.Errorf("Columns = %v, want [id name]", names)
	}
	dest := make([]driver.Value, 2)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if dest[0] != int64(1) || dest[1] != "alice" {
		t.Errorf("row 1 = %v, want [1 alice]", dest)
	}
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if dest[0] != int64(2) || dest[1] != nil {
		t.Errorf("row 2 = %v, want [2 <nil>]", dest)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("Next after last row = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	execResult, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil)
	if err != nil {
		t.Fatalf("ExecContext after Close: %v", err)
	}
	affected, err := execResult.RowsAffected()
	if err != nil || affected != 3 {
		t.Errorf("RowsAffected = %d err %v, want 3", affected, err)
	}
	if err := physical.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestQueryExtendedBinding(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != "SELECT $1, $2" {
			peer.Errorf("parse sql = %q err %v", sql, err)
			return
		}
		payload, ok = expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(payload)
		if err != nil || len(params) != 2 || string(params[0]) != "42" || string(params[1]) != testHello {
			peer.Errorf("bind params = %q err %v", params, err)
			return
		}
		payload, ok = expectMessage(peer, wire.MsgDescribe)
		if !ok {
			return
		}
		kind, _, err := wire.DecodeDescribe(payload)
		if err != nil || kind != 'P' {
			peer.Errorf("describe kind = %q err %v", kind, err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgExecute); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		if err := peer.RowDescription([]wire.ColumnDescription{
			{Name: "n", TypeOID: 999999, TypeLen: 4, TypeMod: -1, Format: 1},
		}); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte{0, 0, 0, 0, 0, 0, 0, 42}}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT $1, $2", []driver.NamedValue{
		{Ordinal: 1, Value: int64(42)},
		{Ordinal: 2, Value: testHello},
	})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	// A binary-format unknown column is bytes, per the unknown-type fallback.
	raw, ok := dest[0].([]byte)
	if !ok || len(raw) != 8 || raw[7] != 42 {
		t.Errorf("value = %#v, want binary bytes ending in 42", dest[0])
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = physical.Close()
}

func TestExecExtended(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgParse); !ok {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(payload)
		if err != nil || len(params) != 1 || string(params[0]) != "7" {
			peer.Errorf("bind params = %q err %v", params, err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgExecute); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		if err := peer.CommandComplete("INSERT 0 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	execResult, err := physical.ExecContext(context.Background(), "INSERT INTO t VALUES ($1)", []driver.NamedValue{
		{Ordinal: 1, Value: int64(7)},
	})
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	affected, err := execResult.RowsAffected()
	if err != nil || affected != 1 {
		t.Errorf("RowsAffected = %d err %v, want 1", affected, err)
	}
	if _, err := execResult.LastInsertId(); err == nil {
		t.Error("LastInsertId succeeded, want unavailable")
	}
	_ = physical.Close()
}

func TestQueryServerErrorKeepsConnection(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateNoTable},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "relation does not exist"},
		)
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("SET"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.QueryContext(context.Background(), "SELECT * FROM missing", nil)
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != testSQLStateNoTable {
		t.Fatalf("error = %v, want SQLSTATE 42P01", err)
	}
	if _, err := physical.ExecContext(context.Background(), "SET x = 1", nil); err != nil {
		t.Fatalf("Exec after server error: %v", err)
	}
	_ = physical.Close()
}

func TestQueryEarlyCloseDrains(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		for _, id := range []string{"1", "2", "3"} {
			if err := peer.DataRow([][]byte{[]byte(id), []byte("x")}); err != nil {
				peer.Errorf("DataRow: %v", err)
				return
			}
		}
		if err := peer.CommandComplete("SELECT 3"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("DELETE 0"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("early Close: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "DELETE FROM t", nil); err != nil {
		t.Fatalf("Exec after early Close: %v", err)
	}
	_ = physical.Close()
}

// TestQueryBatchSkipsColumnlessStatement proves a statement that returns no
// columns between two column-returning statements is not announced as an empty
// result set: the later set stays reachable and the session stays usable.
func TestQueryBatchSkipsColumnlessStatement(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.CommandComplete("SELECT 1")
		// The UPDATE returns no columns at all.
		_ = peer.CommandComplete("UPDATE 1")
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("2")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1; UPDATE t SET x=1; SELECT 2", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer func() { _ = result.Close() }()

	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != int64(1) {
		t.Fatalf("first set row = %v, err %v", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("second Next = %v, want EOF for the first set", err)
	}
	if !result.(driver.RowsNextResultSet).HasNextResultSet() {
		t.Fatal("HasNextResultSet = false, want the later statement's set")
	}
	if err := result.(driver.RowsNextResultSet).NextResultSet(); err != nil {
		t.Fatalf("NextResultSet: %v", err)
	}
	if names := result.Columns(); len(names) != 1 {
		t.Fatalf("second set columns = %v, want the column-returning statement's single column", names)
	}
	if err := result.Next(dest); err != nil || dest[0] != int64(2) {
		t.Fatalf("second set row = %v, err %v (want 2 from the last statement)", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("end of second set = %v, want EOF", err)
	}
	if physical.netConn == nil {
		t.Fatal("the connection was retired although the server behaved legally")
	}
}

func TestQueryMultipleResultSets(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.RowDescription(selectColumns()[1:])
		_ = peer.DataRow([][]byte{[]byte("two")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1; SELECT 2", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != int64(1) {
		t.Fatalf("first set row = %v, err %v", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("second Next = %v, want EOF for the first set", err)
	}
	if !result.(driver.RowsNextResultSet).HasNextResultSet() {
		t.Fatal("HasNextResultSet = false before reading ReadyForQuery")
	}
	if err := result.(driver.RowsNextResultSet).NextResultSet(); err != nil {
		t.Fatalf("NextResultSet: %v", err)
	}
	if names := result.Columns(); len(names) != 1 || names[0] != "name" {
		t.Fatalf("second set columns = %v, want [name]", names)
	}
	dest = make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != "two" {
		t.Fatalf("second set row = %v, err %v", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("next = %v, want EOF", err)
	}
	if err := result.(driver.RowsNextResultSet).NextResultSet(); !errors.Is(err, io.EOF) {
		t.Fatalf("NextResultSet = %v, want EOF after ReadyForQuery", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after multiple result sets: %v", err)
	}
	_ = physical.Close()
}

func TestCloseDrainsMultipleResultSets(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.RowDescription(selectColumns()[1:])
		_ = peer.DataRow([][]byte{[]byte("two")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1; SELECT 2", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close during a later set: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after early close: %v", err)
	}
	_ = physical.Close()
}

func TestNextResultSetTrailingError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateNoTable},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "relation does not exist"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1; SELECT missing", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	_ = result.Next(dest)
	err = result.(driver.RowsNextResultSet).NextResultSet()
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != testSQLStateNoTable {
		t.Fatalf("NextResultSet error = %v, want SQLSTATE 42P01", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close after trailing error: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after trailing error: %v", err)
	}
	_ = physical.Close()
}

// TestNextResultSetSkipsColumnlessStatement proves advancing without draining
// does not turn a column-less statement into an empty result set, so the set
// after it is not read past.
func TestNextResultSetSkipsColumnlessStatement(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.CommandComplete("UPDATE 1")
		_ = peer.RowDescription(selectColumns()[1:])
		_ = peer.DataRow([][]byte{[]byte("two")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1; UPDATE t SET x = 1; SELECT 2", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != int64(1) {
		t.Fatalf("first row = %v, err %v", dest, err)
	}
	if err := result.(driver.RowsNextResultSet).NextResultSet(); err != nil {
		t.Fatalf("NextResultSet: %v", err)
	}
	if names := result.Columns(); len(names) != 1 || names[0] != testColumnName {
		t.Fatalf("columns after the column-less statement = %v, want [%s]", names, testColumnName)
	}
	dest = make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != "two" {
		t.Fatalf("second set row = %v, err %v", dest, err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = physical.Close()
}

// TestNextResultSetReportsMidSetError proves a server error inside a result set
// reaches a caller that advances result sets, not only one that drains rows.
func TestNextResultSetReportsMidSetError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("1")})
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "22012"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "division by zero"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1/0", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	var serverErr *Error
	if err := result.Next(dest); !errors.As(err, &serverErr) || serverErr.Code != "22012" {
		t.Fatalf("Next error = %v, want SQLSTATE 22012", err)
	}
	serverErr = nil
	if err := result.(driver.RowsNextResultSet).NextResultSet(); !errors.As(err, &serverErr) || serverErr.Code != "22012" {
		t.Fatalf("NextResultSet error = %v, want the same server error", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = physical.Close()
}
func TestQueryContextDeadlineRetires(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns()[:1])
		// Stall before the first row so the client deadline expires.
		_, _, _ = peer.ReadMessage()
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	result, err := physical.QueryContext(ctx, "SELECT id FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err == nil {
		t.Fatal("Next succeeded, want deadline error")
	}
	_ = result.Close()
	if physical.netConn != nil {
		t.Error("connection was not retired after a read failure")
	}
	if _, err := physical.ExecContext(context.Background(), "SELECT 1", nil); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("Exec on retired connection = %v, want ErrBadConn", err)
	}
}

func TestQueryNoRows(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("INSERT 0 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if names := result.Columns(); len(names) != 0 {
		t.Errorf("Columns = %v, want none", names)
	}
	if err := result.Next(nil); !errors.Is(err, io.EOF) {
		t.Errorf("Next = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	_ = physical.Close()
}

func TestQuerySimpleAsyncMessages(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"}); err != nil {
			peer.Errorf("NoticeResponse: %v", err)
			return
		}
		if err := peer.WriteMessage(wire.MsgParameterStatus,
			wire.EncodeParameterStatus("application_name", "async")); err != nil {
			peer.Errorf("ParameterStatus: %v", err)
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("1"), []byte("alice")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.NotificationResponse(1234, "channel", "payload"); err != nil {
			peer.Errorf("NotificationResponse: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("2"), []byte("bob")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 2"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := result.Next(dest); err != nil || dest[0] != int64(1) {
		t.Fatalf("first row = %v, err %v", dest, err)
	}
	if err := result.Next(dest); err != nil || dest[0] != int64(2) {
		t.Fatalf("second row = %v, err %v", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("Next = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := physical.params["application_name"]; got != "async" {
		t.Errorf("application_name = %q, want async from async ParameterStatus", got)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after async messages: %v", err)
	}
	_ = physical.Close()
}

func TestQueryExtendedErrorKeepsConnection(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !drainUntilSync(peer) {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		if err := peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "23505"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: testDuplicateKey},
		); err != nil {
			peer.Errorf("ErrorResponse: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.QueryContext(context.Background(), "INSERT INTO t VALUES ($1)", []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
	})
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != "23505" {
		t.Fatalf("error = %v, want SQLSTATE 23505", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after extended error: %v", err)
	}
	_ = physical.Close()
}

func TestRowsCloseTrailingError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("1"), []byte("alice")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "22012"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "division by zero"},
		); err != nil {
			peer.Errorf("ErrorResponse: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT 1/0 FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := result.Next(dest); err != nil {
		t.Fatalf("Next: %v", err)
	}
	closeErr := result.Close()
	var serverErr *Error
	if !errors.As(closeErr, &serverErr) || serverErr.Code != "22012" {
		t.Fatalf("Close error = %v, want SQLSTATE 22012", closeErr)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after trailing error: %v", err)
	}
	_ = physical.Close()
}

// TestExecReportsTrailingError proves a batch whose first statement completes
// and whose later statement fails reports the server error instead of the
// first completion tag.
func TestExecReportsTrailingError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("SET"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "22012"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "division by zero"},
		); err != nil {
			peer.Errorf("ErrorResponse: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		_ = peer.CommandComplete("UPDATE 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.ExecContext(context.Background(), "SET x = 1; SELECT 1/0", nil)
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != "22012" {
		t.Fatalf("Exec error = %v, want SQLSTATE 22012 from the trailing statement", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after trailing error: %v", err)
	}
	_ = physical.Close()
}

// TestQueryToleratesByteWiseFragmentation proves the driver reassembles frames
// when the server writes one byte at a time.
func TestQueryToleratesByteWiseFragmentation(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		peer.SetWriteChunk(1)
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.SendResult(selectColumns(), [][][]byte{{[]byte("1"), []byte("alice")}}, "SELECT 1", wire.StatusIdle); err != nil {
			peer.Errorf("SendResult: %v", err)
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect through a byte-wise peer: %v", err)
	}
	defer func() { _ = physical.Close() }()
	rows, err := physical.QueryContext(context.Background(), "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	values := make([]driver.Value, 2)
	if err := rows.Next(values); err != nil {
		t.Fatalf("Next: %v", err)
	}
	if values[0] != int64(1) || values[1] != "alice" {
		t.Errorf("row = %#v, want [1 alice]", values)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestExecDiscardsReturningRows(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("1"), []byte("alice")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("INSERT 0 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	execResult, err := physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1) RETURNING id, name", nil)
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if affected, err := execResult.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("RowsAffected = %d, %v, want 1", affected, err)
	}
	_ = physical.Close()
}

func TestQueryExtendedNoData(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !drainUntilSync(peer) {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.WriteMessage(wire.MsgNoData, nil)
		if err := peer.CommandComplete("UPDATE 2"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "UPDATE t SET x = $1", []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
	})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if columns := result.Columns(); len(columns) != 0 {
		t.Errorf("Columns = %v, want none", columns)
	}
	if err := result.Next(nil); !errors.Is(err, io.EOF) {
		t.Errorf("Next = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after NoData: %v", err)
	}
	_ = physical.Close()
}

func TestQueryExtendedReadyBeforeDescription(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !drainUntilSync(peer) {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		if err := peer.CommandComplete("UPDATE 0"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SET x = $1", []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
	})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if err := result.Next(nil); !errors.Is(err, io.EOF) {
		t.Errorf("Next = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after early completion: %v", err)
	}
	_ = physical.Close()
}

func TestQueryCancelOnlyContextInterruptsRead(t *testing.T) {
	reading := make(chan struct{})
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		close(reading)
		_, _, _ = peer.ReadMessage()
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result, err := physical.QueryContext(ctx, "SELECT id, name FROM t", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	go func() {
		<-reading
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	if err := result.Next(make([]driver.Value, 2)); err == nil {
		t.Fatal("Next succeeded, want cancellation error")
	}
	if elapsed := time.Since(started); elapsed > cancelSyncTimeout+time.Second {
		t.Fatalf("Next took %v, want the cancel window to bound the wait", elapsed)
	}
	_ = result.Close()
	if physical.netConn != nil {
		t.Error("connection was not retired after cancellation")
	}
}

// TestExecFinalTagWithoutCountReportsUnknownRowsAffected proves a batch reports
// the final tag's count, not a stale count from an earlier statement.
func TestExecFinalTagWithoutCountReportsUnknownRowsAffected(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete("UPDATE 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.CommandComplete("SET"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	result, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1; SET x = 1", nil)
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != -1 {
		t.Fatalf("RowsAffected = %d, %v, want -1 for the final SET tag", affected, err)
	}
}

// TestStatementTextRejectsNULBeforeSend proves SQL carrying an embedded NUL is
// refused before any protocol frame is written.
func TestStatementTextRejectsNULBeforeSend(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	const query = "SELECT 1\x00junk"
	if _, err := physical.QueryContext(context.Background(), query, nil); err == nil ||
		!strings.Contains(err.Error(), "NUL") {
		t.Errorf("QueryContext error = %v, want a NUL rejection", err)
	}
	if _, err := physical.ExecContext(context.Background(), query, nil); err == nil ||
		!strings.Contains(err.Error(), "NUL") {
		t.Errorf("ExecContext error = %v, want a NUL rejection", err)
	}
	if _, err := physical.PrepareContext(context.Background(), query); err == nil ||
		!strings.Contains(err.Error(), "NUL") {
		t.Errorf("PrepareContext error = %v, want a NUL rejection", err)
	}
	if physical.netConn == nil {
		t.Error("a pre-send NUL rejection retired the connection")
	}
}

func TestQueryEmptySQL(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgEmptyQueryResponse, nil)
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !expectSimpleQuery(peer) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if err := result.Next(nil); !errors.Is(err, io.EOF) {
		t.Errorf("Next = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil); err != nil {
		t.Fatalf("Exec after empty query: %v", err)
	}
	_ = physical.Close()
}

func TestQueryMalformedParameterStatusRetires(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{0x01, 0x02, 0x03})
		// The client must retire instead of reading another message here.
		_, _, _ = peer.ReadMessage()
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.QueryContext(context.Background(), "SELECT 1", nil); err == nil ||
		!strings.Contains(err.Error(), "ParameterStatus") {
		t.Fatalf("error = %v, want malformed ParameterStatus error", err)
	}
	if physical.netConn != nil {
		t.Error("connection was not retired after a malformed async message")
	}
}

func TestColumnMetadata(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		numericTypmod := int32(10<<16|2) + 4
		negativeScaleTypmod := int32(10<<16|0x7fe) + 4
		columns := []wire.ColumnDescription{
			{Name: "v", TypeOID: 1043, TypeLen: -1, TypeMod: 54, Format: 0},
			{Name: "n", TypeOID: 1700, TypeLen: -1, TypeMod: numericTypmod, Format: 0},
			{Name: "nn", TypeOID: 1700, TypeLen: -1, TypeMod: negativeScaleTypmod, Format: 0},
			{Name: "b", TypeOID: 17, TypeLen: -1, TypeMod: -1, Format: 0},
			{Name: "i", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
		}
		if err := peer.RowDescription(columns); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("x"), []byte("1.00"), []byte("1.00"), []byte("\\x01"), []byte("1")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT v, n, b, i", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	lengths := result.(driver.RowsColumnTypeLength)
	precisions := result.(driver.RowsColumnTypePrecisionScale)
	nullable := result.(driver.RowsColumnTypeNullable)

	if length, ok := lengths.ColumnTypeLength(0); length != 50 || !ok {
		t.Errorf("varchar length = %d, %v, want 50, true", length, ok)
	}
	if precision, scale, ok := precisions.ColumnTypePrecisionScale(1); precision != 10 || scale != 2 || !ok {
		t.Errorf("numeric precision = %d,%d,%v, want 10,2,true", precision, scale, ok)
	}
	if precision, scale, ok := precisions.ColumnTypePrecisionScale(2); precision != 10 || scale != -2 || !ok {
		t.Errorf("negative-scale precision = %d,%d,%v, want 10,-2,true", precision, scale, ok)
	}
	if _, _, ok := precisions.ColumnTypePrecisionScale(0); ok {
		t.Error("varchar reported a numeric precision")
	}
	if length, ok := lengths.ColumnTypeLength(3); length != 0 || ok {
		t.Errorf("bytea length = %d, %v, want unknown", length, ok)
	}
	if length, ok := lengths.ColumnTypeLength(4); length != 0 || ok {
		t.Errorf("int4 length = %d, %v, want unknown (a fixed width is bytes, not characters)", length, ok)
	}
	if possible, ok := nullable.ColumnTypeNullable(0); !possible || ok {
		t.Errorf("nullable = %v, %v, want true,false (unknown)", possible, ok)
	}
	if name := result.(driver.RowsColumnTypeDatabaseTypeName).ColumnTypeDatabaseTypeName(0); name != "VARCHAR" {
		t.Errorf("DatabaseTypeName = %q, want VARCHAR", name)
	}
	if scan := result.(driver.RowsColumnTypeScanType).ColumnTypeScanType(0); scan != reflect.TypeOf("") {
		t.Errorf("ScanType = %v, want string", scan)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = physical.Close()
}

// TestColumnTypeLengthReportsCharactersOnly pins the sql.ColumnType.Length
// contract: a character count for a character type with a declared length, and
// unknown for every fixed-width type whose catalog typlen is a byte size.
func TestColumnTypeLengthReportsCharactersOnly(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		columns := []wire.ColumnDescription{
			{Name: "v", TypeOID: 1043, TypeLen: -1, TypeMod: 54, Format: 0},
			{Name: "c", TypeOID: 1042, TypeLen: -1, TypeMod: 7, Format: 0},
			{Name: "t", TypeOID: 25, TypeLen: -1, TypeMod: -1, Format: 0},
			{Name: "i8", TypeOID: 20, TypeLen: 8, TypeMod: -1, Format: 0},
			{Name: "b", TypeOID: 16, TypeLen: 1, TypeMod: -1, Format: 0},
			{Name: "ts", TypeOID: 1184, TypeLen: 8, TypeMod: -1, Format: 0},
			{Name: "bl", TypeOID: 17, TypeLen: -1, TypeMod: -1, Format: 0},
		}
		if err := peer.RowDescription(columns); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{
			[]byte("x"), []byte("abc"), []byte("t"), []byte("1"),
			[]byte("t"), []byte("2024-01-02 03:04:05+00"), []byte(`\x01`),
		}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.QueryContext(context.Background(), "SELECT v, c, t, i8, b, ts, bl", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	lengths := result.(driver.RowsColumnTypeLength)
	cases := []struct {
		name  string
		index int
		want  int64
		known bool
	}{
		{"varchar(50)", 0, 50, true},
		{"char(3)", 1, 3, true},
		{"text", 2, 0, false},
		{"int8", 3, 0, false},
		{"bool", 4, 0, false},
		{"timestamptz", 5, 0, false},
		{pgTypeBytea, 6, 0, false},
	}
	for _, testCase := range cases {
		length, ok := lengths.ColumnTypeLength(testCase.index)
		if length != testCase.want || ok != testCase.known {
			t.Errorf("%s length = %d, %v, want %d, %v", testCase.name, length, ok, testCase.want, testCase.known)
		}
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_ = physical.Close()
}

// TestColumnTypeLengthReportsSysModeCharacters pins the SQLServer-mode
// character families that DDL creates: varchar(n), char(n), nvarchar(n) and
// nchar(n) resolve to sys-schema catalog entries, so their typmod length must
// be reported from the sys branch instead of being skipped as non-pg_catalog.
func TestColumnTypeLengthReportsSysModeCharacters(t *testing.T) {
	const (
		nvarcharOID = uint32(75101)
		varcharOID  = uint32(75102)
		bpcharOID   = uint32(75103)
		ncharOID    = uint32(75104)
	)
	extra := [][][]byte{
		userCatalogRow(nvarcharOID, schemaSys, "nvarchar", 'b', -1, 0),
		userCatalogRow(varcharOID, schemaSys, "varcharbyte", 'b', -1, 0),
		userCatalogRow(bpcharOID, schemaSys, "bpcharbyte", 'b', -1, 0),
		userCatalogRow(ncharOID, schemaSys, "nchar", 'b', -1, 0),
	}
	columns := []wire.ColumnDescription{
		{Name: "nvc", TypeOID: nvarcharOID, TypeLen: -1, TypeMod: 64, Format: 0},
		{Name: "vc", TypeOID: varcharOID, TypeLen: -1, TypeMod: 124, Format: 0},
		{Name: "ch", TypeOID: bpcharOID, TypeLen: -1, TypeMod: 14, Format: 0},
		{Name: "nch", TypeOID: ncharOID, TypeLen: -1, TypeMod: 14, Format: 0},
		{Name: "nvc_max", TypeOID: nvarcharOID, TypeLen: -1, TypeMod: 0x20000000, Format: 0},
		{Name: "num", TypeOID: 1700, TypeLen: -1, TypeMod: int32(30<<16|10) + 4, Format: 0},
	}
	connection := serveModeTypeResult(t, ModeSQLServer, extra, columns, nil)
	result, err := connection.QueryContext(context.Background(), "SELECT 1", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	lengths := result.(driver.RowsColumnTypeLength)
	cases := []struct {
		name  string
		index int
		want  int64
		known bool
	}{
		{"nvarchar(60)", 0, 60, true},
		{"varchar(120)", 1, 120, true},
		{"char(10)", 2, 10, true},
		{"nchar(10)", 3, 10, true},
		{"nvarchar(max)", 4, 0, false},
		{"numeric(30,10)", 5, 0, false},
	}
	for _, testCase := range cases {
		length, ok := lengths.ColumnTypeLength(testCase.index)
		if length != testCase.want || ok != testCase.known {
			t.Errorf("%s length = %d, %v, want %d, %v", testCase.name, length, ok, testCase.want, testCase.known)
		}
	}
	if name := result.(driver.RowsColumnTypeDatabaseTypeName).ColumnTypeDatabaseTypeName(1); name != "VARCHARBYTE" {
		t.Errorf("varchar DatabaseTypeName = %q, want the actual sys name VARCHARBYTE", name)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
