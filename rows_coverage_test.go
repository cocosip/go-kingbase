package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// queryCovRowsQuery runs one simple query whose script starts with the result
// description and returns the driver rows.
func queryCovRowsQuery(t *testing.T, respond func(*testpeer.Conn)) *rows {
	t.Helper()
	physical := queryCovQueryServer(t, respond)
	result, err := physical.QueryContext(context.Background(), "SELECT 1", nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	typed, ok := result.(*rows)
	if !ok {
		t.Fatalf("QueryContext returned %T, want *rows", result)
	}
	return typed
}

func TestRowsCovTypeDecoderBranches(t *testing.T) {
	// A verified type whose binary layout is not implemented stays raw bytes.
	binaryFallback := typeDecoder(ModePG, schemaPGCatalog, pgTypeMacaddr, 1, nil)
	value, err := binaryFallback([]byte{1, 2, 3, 4, 5, 6})
	if err != nil {
		t.Fatalf("macaddr binary decoder: %v", err)
	}
	raw, ok := value.([]byte)
	if !ok || len(raw) != 6 || raw[0] != 1 {
		t.Errorf("macaddr binary value = %#v, want the raw bytes", value)
	}

	// A format the protocol does not define falls back to the opaque decoder.
	unknownFormat := typeDecoder(ModePG, schemaPGCatalog, "int4", 2, nil)
	if value, err := unknownFormat([]byte("12")); err != nil || value != "12" {
		t.Errorf("format-2 decoder = %#v, %v, want the opaque text value", value, err)
	}

	// A text-format value without a codec stays a string.
	textFallback := typeDecoder(ModePG, "user_schema", "widget", 0, nil)
	if value, err := textFallback([]byte("abc")); err != nil || value != "abc" {
		t.Errorf("unverified text decoder = %#v, %v, want the string value", value, err)
	}
}

func TestRowsCovNextDestMismatch(t *testing.T) {
	result := &rows{columns: []wire.ColumnDescription{{}, {}}}
	if err := result.Next(make([]driver.Value, 1)); err == nil ||
		!strings.Contains(err.Error(), "caller provided") {
		t.Fatalf("Next with one destination = %v, want the destination-count error", err)
	}
}

func TestRowsCovNextFrameErrors(t *testing.T) {
	cases := []struct {
		name    string
		respond func(*testpeer.Conn)
		wantEOF bool
	}{
		{"second RowDescription", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.RowDescription(selectColumns())
		}, false},
		{"copy response", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}, false},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		}, false},
		{"ready for query", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, true},
		{"invalid transaction status", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}, false},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}, false},
		{"malformed DataRow", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.WriteMessage(wire.MsgDataRow, []byte{0x00, 0x01})
		}, false},
		{"DataRow column mismatch", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.DataRow([][]byte{[]byte("1")})
		}, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := queryCovRowsQuery(t, testCase.respond)
			err := result.Next(make([]driver.Value, 2))
			if testCase.wantEOF {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("Next = %v, want EOF", err)
				}
				if !result.ready {
					t.Error("ReadyForQuery did not mark the response finished")
				}
			} else if err == nil {
				t.Fatal("Next succeeded although the response was invalid")
			}
			_ = result.Close()
		})
	}
}

func TestRowsCovFinishResultSetBranches(t *testing.T) {
	firstRow := func(peer *testpeer.Conn) {
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
		_ = peer.CommandComplete("SELECT 1")
	}

	t.Run("notice then pending set", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			firstRow(peer)
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.RowDescription(selectColumns()[:1])
			_ = peer.DataRow([][]byte{[]byte("2")})
			_ = peer.CommandComplete("SELECT 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		defer func() { _ = result.Close() }()
		dest := make([]driver.Value, 2)
		if err := result.Next(dest); err != nil {
			t.Fatalf("Next: %v", err)
		}
		if err := result.Next(dest); !errors.Is(err, io.EOF) {
			t.Fatalf("Next past the first set = %v, want EOF", err)
		}
		if !result.HasNextResultSet() {
			t.Fatal("HasNextResultSet = false, want the pending set")
		}
		next := result
		if err := next.NextResultSet(); err != nil {
			t.Fatalf("NextResultSet: %v", err)
		}
		if names := result.Columns(); len(names) != 1 || names[0] != "id" {
			t.Fatalf("second set columns = %v, want [id]", names)
		}
		if err := result.Next(dest[:1]); err != nil || dest[0] != int64(2) {
			t.Fatalf("second set row = %v, %v", dest[:1], err)
		}
	})

	cases := []struct {
		name  string
		after func(*testpeer.Conn)
	}{
		{"read failure", func(peer *testpeer.Conn) { _ = peer.Close() }},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}},
		{"malformed RowDescription", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		}},
		{"invalid transaction status", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}},
		{"copy response", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
				firstRow(peer)
				testCase.after(peer)
			})
			dest := make([]driver.Value, 2)
			if err := result.Next(dest); err != nil {
				t.Fatalf("first Next: %v", err)
			}
			if err := result.Next(dest); err == nil {
				t.Fatal("second Next succeeded although the set end was invalid")
			}
			_ = result.Close()
		})
	}
}

func TestRowsCovNextResultSetBranches(t *testing.T) {
	rowsBefore := func(peer *testpeer.Conn) {
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
	}

	t.Run("drain reaches ReadyForQuery", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			rowsBefore(peer)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		next := result
		if err := next.NextResultSet(); !errors.Is(err, io.EOF) {
			t.Fatalf("NextResultSet = %v, want EOF", err)
		}
		if !result.ready || !result.finished {
			t.Error("a drain that reached ReadyForQuery did not finish the set")
		}
	})

	t.Run("closed rows", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			rowsBefore(peer)
			_ = peer.CommandComplete("SELECT 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		dest := make([]driver.Value, 2)
		if err := result.Next(dest); err != nil {
			t.Fatalf("Next: %v", err)
		}
		if err := result.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := result.NextResultSet(); !errors.Is(err, io.EOF) {
			t.Fatalf("NextResultSet on a closed result = %v, want EOF", err)
		}
	})

	t.Run("drain error is uncertain", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			rowsBefore(peer)
			// A message the result drain cannot accept before CommandComplete.
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		})
		err := result.NextResultSet()
		if err == nil {
			t.Fatal("NextResultSet succeeded although the drain response was invalid")
		}
		var uncertainErr *UncertainError
		if !errors.As(err, &uncertainErr) {
			t.Fatalf("NextResultSet drain error = %T %v, want *UncertainError", err, err)
		}
	})

	t.Run("notice before the next set", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			rowsBefore(peer)
			_ = peer.CommandComplete("SELECT 1")
			// The column-less statement marks the current response finished, so
			// the notice arrives while the loop is allowed to skip draining.
			_ = peer.CommandComplete("UPDATE 1")
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.RowDescription(selectColumns()[:1])
			_ = peer.DataRow([][]byte{[]byte("2")})
			_ = peer.CommandComplete("SELECT 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		dest := make([]driver.Value, 2)
		if err := result.Next(dest); err != nil {
			t.Fatalf("Next: %v", err)
		}
		if err := result.NextResultSet(); err != nil {
			t.Fatalf("NextResultSet: %v", err)
		}
		if names := result.Columns(); len(names) != 1 || names[0] != "id" {
			t.Fatalf("second set columns = %v, want [id]", names)
		}
		if err := result.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	cases := []struct {
		name       string
		after      func(*testpeer.Conn)
		wantEOF    bool
		wantServer bool
	}{
		{"read failure after completion", func(peer *testpeer.Conn) { _ = peer.Close() }, false, false},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}, false, false},
		{"malformed RowDescription", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		}, false, false},
		{"terminal server error", func(peer *testpeer.Conn) {
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
				wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateNoTable},
				wire.ErrorField{Code: wire.ErrorMessage, Value: "relation does not exist"},
			)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, false, true},
		{"ready after completion", func(peer *testpeer.Conn) {
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, true, false},
		{"invalid transaction status", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}, false, false},
		{"copy response", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}, false, false},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		}, false, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
				rowsBefore(peer)
				_ = peer.CommandComplete("SELECT 1")
				testCase.after(peer)
			})
			err := result.NextResultSet()
			if testCase.wantEOF {
				if !errors.Is(err, io.EOF) {
					t.Fatalf("NextResultSet = %v, want EOF", err)
				}
				return
			}
			if err == nil {
				t.Fatal("NextResultSet succeeded although the response was invalid")
			}
			if testCase.wantServer {
				var serverErr *Error
				if !errors.As(err, &serverErr) || serverErr.Code != testSQLStateNoTable {
					t.Errorf("error = %v, want SQLSTATE %s", err, testSQLStateNoTable)
				}
			}
			_ = result.Close()
		})
	}
}

// TestRowsCovNextResultSetSkipsNoticeBeforeNextSet pins the re-drain guard: an
// asynchronous notice between the previous set's CommandComplete and the next
// RowDescription must be skipped, not treated as a sign that the set is still
// open, and the session must stay usable afterwards.
func TestRowsCovNextResultSetSkipsNoticeBeforeNextSet(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
		_ = peer.RowDescription(selectColumns()[:1])
		_ = peer.DataRow([][]byte{[]byte("2")})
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
	next := result.(driver.RowsNextResultSet)
	if err := next.NextResultSet(); err != nil {
		t.Fatalf("NextResultSet with a notice before the next set: %v", err)
	}
	if names := result.Columns(); len(names) != 1 || names[0] != "id" {
		t.Fatalf("second set columns = %v, want [id]", names)
	}
	dest := make([]driver.Value, 1)
	if err := result.Next(dest); err != nil || dest[0] != int64(2) {
		t.Fatalf("second set row = %v, err %v, want 2", dest, err)
	}
	if err := result.Next(dest); !errors.Is(err, io.EOF) {
		t.Fatalf("end of second set = %v, want EOF", err)
	}
	if err := result.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if physical.netConn == nil {
		t.Fatal("the connection was retired although the notice was legal")
	}
	execResult, err := physical.ExecContext(context.Background(), "UPDATE t SET x = 1", nil)
	if err != nil {
		t.Fatalf("Exec after the notice: %v", err)
	}
	if affected, err := execResult.RowsAffected(); err != nil || affected != 1 {
		t.Errorf("RowsAffected = %d, err %v, want 1", affected, err)
	}
}

// queryCovResultSetScript answers one simple query with sets result sets of one
// row each.
func queryCovResultSetScript(peer *testpeer.Conn, sets int) {
	for i := 0; i < sets; i++ {
		if err := peer.RowDescription(selectColumns()[:1]); err != nil {
			peer.Errorf("RowDescription %d: %v", i, err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte(strconv.Itoa(i))}); err != nil {
			peer.Errorf("DataRow %d: %v", i, err)
			return
		}
		if err := peer.CommandComplete("SELECT 1"); err != nil {
			peer.Errorf("CommandComplete %d: %v", i, err)
			return
		}
	}
}

func TestRowsCovResultSetLimit(t *testing.T) {
	t.Run("finishResultSet", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			queryCovResultSetScript(peer, maxResultSets)
			// One more description reaches the limit without waiting for a full
			// set the driver never reads.
			if err := peer.RowDescription(selectColumns()[:1]); err != nil {
				peer.Errorf("RowDescription beyond the limit: %v", err)
			}
		})
		next := result
		for i := 0; i < maxResultSets-1; i++ {
			if err := next.NextResultSet(); err != nil {
				t.Fatalf("NextResultSet %d: %v", i, err)
			}
		}
		dest := make([]driver.Value, 1)
		if err := result.Next(dest); err != nil {
			t.Fatalf("row of the last allowed set: %v", err)
		}
		if err := result.Next(dest); err == nil ||
			!strings.Contains(err.Error(), "more than") {
			t.Fatalf("Next past the set limit = %v, want the result-set limit error", err)
		}
	})

	t.Run("NextResultSet", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			queryCovResultSetScript(peer, maxResultSets)
		})
		next := result
		for i := 0; i < maxResultSets-1; i++ {
			if err := next.NextResultSet(); err != nil {
				t.Fatalf("NextResultSet %d: %v", i, err)
			}
		}
		if err := next.NextResultSet(); err == nil ||
			!strings.Contains(err.Error(), "more than") {
			t.Fatalf("NextResultSet past the set limit = %v, want the result-set limit error", err)
		}
	})
}

func TestRowsCovCloseBranches(t *testing.T) {
	oneRow := func(peer *testpeer.Conn) {
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
	}

	t.Run("drain reaches ReadyForQuery", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			oneRow(peer)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err := result.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if result.conn.txStatus != wire.StatusIdle {
			t.Errorf("txStatus = %q, want idle after the drained ReadyForQuery", result.conn.txStatus)
		}
	})

	t.Run("drain reports server error", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			oneRow(peer)
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
				wire.ErrorField{Code: wire.ErrorCode, Value: "22012"},
				wire.ErrorField{Code: wire.ErrorMessage, Value: "division by zero"},
			)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		err := result.Close()
		var serverErr *Error
		if !errors.As(err, &serverErr) || serverErr.Code != "22012" {
			t.Fatalf("Close error = %v, want SQLSTATE 22012", err)
		}
		if result.conn.netConn == nil {
			t.Error("a definite server error retired the connection")
		}
	})

	t.Run("drainToReady reports server error", func(t *testing.T) {
		result := queryCovRowsQuery(t, func(peer *testpeer.Conn) {
			oneRow(peer)
			_ = peer.CommandComplete("SELECT 1")
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
				wire.ErrorField{Code: wire.ErrorCode, Value: "23505"},
				wire.ErrorField{Code: wire.ErrorMessage, Value: testDuplicateKey},
			)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		err := result.Close()
		var serverErr *Error
		if !errors.As(err, &serverErr) || serverErr.Code != "23505" {
			t.Fatalf("Close error = %v, want SQLSTATE 23505", err)
		}
	})
}
