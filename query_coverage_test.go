package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// queryCovNetConn is an in-memory net.Conn whose deadlines always succeed. It
// lets a command reach its write/read step without a real socket.
type queryCovNetConn struct{}

func (queryCovNetConn) Read([]byte) (int, error)         { return 0, errors.New("queryCovNetConn: no reads") }
func (queryCovNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (queryCovNetConn) Close() error                     { return nil }
func (queryCovNetConn) LocalAddr() net.Addr              { return nil }
func (queryCovNetConn) RemoteAddr() net.Addr             { return nil }
func (queryCovNetConn) SetDeadline(time.Time) error      { return nil }
func (queryCovNetConn) SetReadDeadline(time.Time) error  { return nil }
func (queryCovNetConn) SetWriteDeadline(time.Time) error { return nil }

// queryCovDeadlineErrConn fails every deadline update.
type queryCovDeadlineErrConn struct {
	queryCovNetConn
	err error
}

func (c queryCovDeadlineErrConn) SetDeadline(time.Time) error { return c.err }

// queryCovErrWriter fails every write, which surfaces at the next bufio flush.
type queryCovErrWriter struct{}

func (queryCovErrWriter) Write([]byte) (int, error) {
	return 0, errors.New("queryCovErrWriter: write failed")
}

// queryCovOwnerFunc adapts a Close implementation to resultOwner.
type queryCovOwnerFunc func() error

func (f queryCovOwnerFunc) Close() error { return f() }

// queryCovQueryServer returns a connected conn whose peer answers the simple
// query the test sends with the supplied script.
func queryCovQueryServer(t *testing.T, respond func(*testpeer.Conn)) *conn {
	t.Helper()
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		respond(peer)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return physical
}

// queryCovDrainConn returns a connected conn whose peer waits for the trigger
// the test writes after Connect, so a response can be consumed by a low-level
// reader such as drainToReady or collectCommandResult.
func queryCovDrainConn(t *testing.T, respond func(*testpeer.Conn)) *conn {
	t.Helper()
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		respond(peer)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := physical.writer.WriteMessage(wire.MsgQuery, wire.EncodeQuery("SELECT 1")); err != nil {
		t.Fatalf("trigger: %v", err)
	}
	return physical
}

func TestQueryCovBeginCommandBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("retired connection", func(t *testing.T) {
		if err := (&conn{}).beginCommand(ctx); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("error = %v, want ErrBadConn", err)
		}
	})

	t.Run("notice reentry", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}}
		c.inNotice.Store(1)
		if err := c.beginCommand(ctx); !errors.Is(err, errNoticeReentry) {
			t.Fatalf("error = %v, want errNoticeReentry", err)
		}
	})

	t.Run("open rows close fails", func(t *testing.T) {
		want := errors.New("rows close failed")
		c := &conn{netConn: queryCovNetConn{}}
		c.activeRows = queryCovOwnerFunc(func() error { return want })
		if err := c.beginCommand(ctx); !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	})

	t.Run("open rows close retires", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}}
		c.activeRows = queryCovOwnerFunc(func() error {
			c.retire()
			return nil
		})
		if err := c.beginCommand(ctx); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("error = %v, want ErrBadConn", err)
		}
		if c.netConn != nil {
			t.Error("retired connection still had a socket")
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		c := &conn{netConn: queryCovNetConn{}}
		if err := c.beginCommand(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("unstoppable watcher", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}, stopWatch: func() bool { return false }}
		if err := c.beginCommand(ctx); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("error = %v, want ErrBadConn", err)
		}
		if c.netConn != nil || c.stopWatch != nil {
			t.Error("an unstoppable watcher did not retire and clear the connection")
		}
	})

	t.Run("stopped watcher cleared", func(t *testing.T) {
		stopped := false
		c := &conn{netConn: queryCovNetConn{}, stopWatch: func() bool {
			stopped = true
			return true
		}}
		if err := c.beginCommand(ctx); err != nil {
			t.Fatalf("beginCommand: %v", err)
		}
		if !stopped || c.stopWatch == nil {
			t.Error("a stoppable watcher was not stopped before a new watcher was armed")
		}
		c.endCommand()
	})

	t.Run("deadline set fails", func(t *testing.T) {
		c := &conn{netConn: queryCovDeadlineErrConn{err: errors.New("deadline broke")}}
		deadlineCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		err := c.beginCommand(deadlineCtx)
		if err == nil || !strings.Contains(err.Error(), "set deadline") {
			t.Fatalf("error = %v, want the set-deadline failure", err)
		}
		if c.netConn != nil {
			t.Error("a failed deadline update did not retire the connection")
		}
	})

	t.Run("deadline clear fails", func(t *testing.T) {
		c := &conn{netConn: queryCovDeadlineErrConn{err: errors.New("deadline broke")}}
		err := c.beginCommand(ctx)
		if err == nil || !strings.Contains(err.Error(), "clear deadline") {
			t.Fatalf("error = %v, want the clear-deadline failure", err)
		}
	})
}

func TestQueryCovClassifyHelpers(t *testing.T) {
	if err := markUncertain(nil); err != nil {
		t.Errorf("markUncertain(nil) = %v, want nil", err)
	}
	if err := markUncertain(driver.ErrBadConn); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("markUncertain(ErrBadConn) = %v, want ErrBadConn", err)
	}
	joined := commandError(errors.New("first"), errors.New("second"))
	if joined == nil || !strings.Contains(joined.Error(), "first") || !strings.Contains(joined.Error(), "second") {
		t.Errorf("commandError joined = %v, want both errors", joined)
	}
	if commandError(nil, nil) != nil {
		t.Error("commandError(nil, nil) was non-nil")
	}
}

func TestQueryCovSetTxStatusMalformedPayload(t *testing.T) {
	c := &conn{}
	if err := c.setTxStatus(nil); err == nil {
		t.Error("setTxStatus(nil) succeeded")
	}
	if err := c.setTxStatus([]byte{'I', 'I'}); err == nil {
		t.Error("setTxStatus accepted a two-byte payload")
	}
}

func TestQueryCovHandleAsyncParameterTooLong(t *testing.T) {
	c := &conn{}
	payload := wire.EncodeParameterStatus(strings.Repeat("n", maxSessionParameterNameBytes+1), "v")
	handled, err := c.handleAsync(wire.MsgParameterStatus, payload)
	if !handled || err == nil {
		t.Fatalf("handleAsync = handled %v, err %v, want a parameter-name failure", handled, err)
	}
}

func TestQueryCovSimpleSendFailures(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{}).querySimple(ctx, "SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("querySimple on a retired connection = %v, want ErrBadConn", err)
	}
	if _, err := (&conn{}).execSimple(ctx, "SELECT 1", false); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("execSimple on a retired connection = %v, want ErrBadConn", err)
	}
	failing := func() *conn {
		return &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
	}
	if _, err := failing().querySimple(ctx, "SELECT 1"); err == nil {
		t.Error("querySimple succeeded although the write failed")
	}
	if _, err := failing().execSimple(ctx, "SELECT 1", false); err == nil {
		t.Error("execSimple succeeded although the write failed")
	}
}

func TestQueryCovExtendedSendFailures(t *testing.T) {
	ctx := context.Background()
	values := []driver.Value{int64(1)}
	if _, err := (&conn{}).queryExtended(ctx, "SELECT $1", []driver.Value{struct{}{}}, nil); err == nil {
		t.Error("queryExtended accepted an unsupported parameter type")
	}
	if _, err := (&conn{}).execExtended(ctx, "SELECT $1", []driver.Value{struct{}{}}, nil, false); err == nil {
		t.Error("execExtended accepted an unsupported parameter type")
	}
	if _, err := (&conn{}).queryExtended(ctx, "SELECT $1", values, nil); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("queryExtended on a retired connection = %v, want ErrBadConn", err)
	}
	if _, err := (&conn{}).execExtended(ctx, "SELECT $1", values, nil, false); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("execExtended on a retired connection = %v, want ErrBadConn", err)
	}
	failing := func() *conn {
		return &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
	}
	if _, err := failing().queryExtended(ctx, "SELECT $1", values, nil); err == nil {
		t.Error("queryExtended succeeded although the flush failed")
	}
	if _, err := failing().execExtended(ctx, "SELECT $1", values, nil, false); err == nil {
		t.Error("execExtended succeeded although the flush failed")
	}
	// A payload larger than the writer buffer fails on the buffered write; a
	// small one fails on the flush.
	longQuery := "SELECT '" + strings.Repeat("x", 6000) + "'"
	if err := failing().sendExtended(longQuery, nil, nil, true); err == nil {
		t.Error("sendExtended succeeded although the buffered write failed")
	}
	if err := failing().sendExtended("SELECT 1", nil, nil, false); err == nil {
		t.Error("sendExtended succeeded although the flush failed")
	}
}

// queryCovExtendedServer answers one extended-protocol batch with respond.
func queryCovExtendedServer(t *testing.T, respond func(*testpeer.Conn)) *conn {
	t.Helper()
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !drainUntilSync(peer) {
			return
		}
		respond(peer)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return physical
}

func TestQueryCovAwaitExtendedDescriptionBranches(t *testing.T) {
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}

	t.Run("notice then description", func(t *testing.T) {
		physical := queryCovExtendedServer(t, func(peer *testpeer.Conn) {
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.RowDescription(selectColumns())
			_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
			_ = peer.CommandComplete("SELECT 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		result, err := physical.QueryContext(context.Background(), "SELECT $1", args)
		if err != nil {
			t.Fatalf("QueryContext: %v", err)
		}
		if names := result.Columns(); len(names) != 2 {
			t.Errorf("Columns = %v, want the described set", names)
		}
		if err := result.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	cases := []struct {
		name    string
		respond func(*testpeer.Conn)
	}{
		{"read failure", func(peer *testpeer.Conn) { _ = peer.Close() }},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}},
		{"malformed RowDescription", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		}},
		{"copy response", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgReadyForQuery, wire.EncodeReadyForQuery(wire.StatusIdle))
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			physical := queryCovExtendedServer(t, testCase.respond)
			if _, err := physical.QueryContext(context.Background(), "SELECT $1", args); err == nil {
				t.Fatal("QueryContext succeeded although the response was invalid")
			}
		})
	}
}

func TestQueryCovBeginCommandFinishesCopy(t *testing.T) {
	done := make(chan struct{})
	close(done)
	c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
	// A COPY stream whose completion already marked the connection bad: the
	// next command aborts it and finds a retired socket.
	c.setActiveCopy(&copyIn{conn: c, done: done, closed: true, bad: true})
	if err := c.beginCommand(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("beginCommand error = %v, want ErrBadConn after the COPY shutdown", err)
	}
	if c.currentCopy() != nil {
		t.Error("the finished COPY stream stayed registered")
	}
}

func TestQueryCovRewriteParameterErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{}).QueryContext(ctx, "SELECT $1 ?", nil); err == nil {
		t.Error("QueryContext accepted mixed placeholders")
	}
	if _, err := (&conn{}).ExecContext(ctx, "SELECT $1 ?", nil); err == nil {
		t.Error("ExecContext accepted mixed placeholders")
	}
}

func TestQueryCovCopyOutRejections(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{}).QueryContext(ctx, "COPY t TO STDOUT",
		[]driver.NamedValue{{Ordinal: 1, Value: int64(1)}}); !errors.Is(err, errCopyOutWithArgs) {
		t.Fatalf("COPY TO STDOUT with arguments error = %v, want errCopyOutWithArgs", err)
	}

	physical := queryCovQueryServer(t, func(peer *testpeer.Conn) {
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateNoTable},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "relation does not exist"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
	})
	_, err := physical.QueryContext(ctx, "COPY t TO STDOUT", nil)
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != testSQLStateNoTable {
		t.Fatalf("COPY TO STDOUT error = %v, want SQLSTATE %s", err, testSQLStateNoTable)
	}
	if physical.netConn == nil {
		t.Error("a server error retired a reusable connection")
	}
}

func TestQueryCovAwaitFirstResultBranches(t *testing.T) {
	cases := []struct {
		name    string
		respond func(*testpeer.Conn)
	}{
		{"malformed RowDescription", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		}},
		{"invalid ReadyForQuery status", func(peer *testpeer.Conn) {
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
			physical := queryCovQueryServer(t, testCase.respond)
			if _, err := physical.QueryContext(context.Background(), "SELECT 1", nil); err == nil {
				t.Fatal("QueryContext succeeded although the response was invalid")
			}
			if physical.netConn != nil {
				t.Error("an invalid response did not retire the connection")
			}
		})
	}
}

// collectResult runs one collectCommandResult(true) over a scripted response.
func collectResult(t *testing.T, respond func(*testpeer.Conn)) (*result, error) {
	t.Helper()
	physical := queryCovDrainConn(t, respond)
	commandResult, err := physical.collectCommandResult(true)
	if err != nil {
		return nil, err
	}
	typed, ok := commandResult.(*result)
	if !ok {
		t.Fatalf("collectCommandResult returned %T, want *result", commandResult)
	}
	return typed, nil
}

func TestQueryCovCollectCommandResultBranches(t *testing.T) {
	oneColumn := selectColumns()[:1]

	t.Run("malformed CommandComplete", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgCommandComplete, []byte("INSERT"))
		}); err == nil {
			t.Error("collectCommandResult accepted a CommandComplete without a terminator")
		}
	})

	t.Run("malformed RowDescription with capture", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		}); err == nil {
			t.Error("collectCommandResult accepted a malformed RowDescription")
		}
	})

	t.Run("capture rejects multiple columns", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		if got.lastInsertIDErr == nil || !strings.Contains(got.lastInsertIDErr.Error(), "2 columns") {
			t.Errorf("lastInsertIDErr = %v, want a multiple-columns failure", got.lastInsertIDErr)
		}
	})

	t.Run("capture rejects multiple rows", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.DataRow([][]byte{[]byte("1")})
			_ = peer.DataRow([][]byte{[]byte("2")})
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		if got.lastInsertIDErr == nil || !strings.Contains(got.lastInsertIDErr.Error(), "multiple rows") {
			t.Errorf("lastInsertIDErr = %v, want a multiple-rows failure", got.lastInsertIDErr)
		}
	})

	t.Run("capture rejects malformed DataRow", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.WriteMessage(wire.MsgDataRow, []byte{0x00, 0x01})
		}); err == nil {
			t.Error("collectCommandResult accepted a malformed DataRow")
		}
	})

	t.Run("capture rejects multiple values", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.DataRow([][]byte{[]byte("1"), []byte("2")})
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		if got.lastInsertIDErr == nil || !strings.Contains(got.lastInsertIDErr.Error(), "2 values") {
			t.Errorf("lastInsertIDErr = %v, want a multiple-values failure", got.lastInsertIDErr)
		}
	})

	t.Run("capture rejects NULL", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.DataRow([][]byte{nil})
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		if got.lastInsertIDErr == nil || !strings.Contains(got.lastInsertIDErr.Error(), "NULL") {
			t.Errorf("lastInsertIDErr = %v, want a NULL failure", got.lastInsertIDErr)
		}
	})

	t.Run("capture rejects no generated ID", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		if got.lastInsertIDErr == nil || !strings.Contains(got.lastInsertIDErr.Error(), "no generated ID") {
			t.Errorf("lastInsertIDErr = %v, want a no-row failure", got.lastInsertIDErr)
		}
	})

	t.Run("capture of one generated ID", func(t *testing.T) {
		got, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.RowDescription(oneColumn)
			_ = peer.DataRow([][]byte{[]byte("42")})
			_ = peer.CommandComplete("INSERT 0 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		if err != nil {
			t.Fatalf("collectCommandResult: %v", err)
		}
		id, err := got.LastInsertId()
		if err != nil || id != 42 {
			t.Errorf("LastInsertId = %d, %v, want 42", id, err)
		}
	})

	t.Run("invalid ReadyForQuery status", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.CommandComplete("SET")
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}); err == nil {
			t.Error("collectCommandResult accepted an invalid transaction status")
		}
	})

	t.Run("copy response during command", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.CommandComplete("SET")
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}); !errors.Is(err, errUnexpectedCopyResponse) {
			t.Errorf("error = %v, want errUnexpectedCopyResponse", err)
		}
	})

	t.Run("unexpected message during command", func(t *testing.T) {
		if _, err := collectResult(t, func(peer *testpeer.Conn) {
			_ = peer.CommandComplete("SET")
			_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
		}); err == nil || !strings.Contains(err.Error(), "unexpected message") {
			t.Errorf("error = %v, want an unexpected-message failure", err)
		}
	})
}

func TestQueryCovDrainToReadyBranches(t *testing.T) {
	cases := []struct {
		name    string
		respond func(*testpeer.Conn)
		wantErr bool
	}{
		{"async notice then ready", func(peer *testpeer.Conn) {
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, false},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}, true},
		{"invalid transaction status", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}, true},
		{"error response then ready", func(peer *testpeer.Conn) {
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
				wire.ErrorField{Code: wire.ErrorCode, Value: "23505"},
				wire.ErrorField{Code: wire.ErrorMessage, Value: testDuplicateKey},
			)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, true},
		{"copy response", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgCopyData, []byte("x"))
		}, true},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
		}, true},
		{"read failure", func(peer *testpeer.Conn) {
			_ = peer.Close()
		}, true},
		{"drainable messages", func(peer *testpeer.Conn) {
			_ = peer.CommandComplete("SET")
			_ = peer.WriteMessage(wire.MsgEmptyQueryResponse, nil)
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgBindComplete, nil)
			_ = peer.WriteMessage(wire.MsgNoData, nil)
			_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription(nil))
			_ = peer.WriteMessage(wire.MsgCloseComplete, nil)
			_ = peer.RowDescription(selectColumns())
			_ = peer.DataRow([][]byte{[]byte("1"), []byte("x")})
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			physical := queryCovDrainConn(t, testCase.respond)
			err := physical.drainToReady()
			if testCase.wantErr && err == nil {
				t.Fatal("drainToReady succeeded, want an error")
			}
			if !testCase.wantErr && err != nil {
				t.Fatalf("drainToReady: %v", err)
			}
		})
	}
}

func TestQueryCovDrainCurrentResultBranches(t *testing.T) {
	cases := []struct {
		name      string
		respond   func(*testpeer.Conn)
		wantReady bool
		wantErr   bool
	}{
		{"async notice then completion", func(peer *testpeer.Conn) {
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.CommandComplete("SET")
		}, false, false},
		{"malformed async parameter", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		}, false, true},
		{"ready for query", func(peer *testpeer.Conn) {
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}, true, false},
		{"invalid transaction status", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		}, true, true},
		{"unexpected RowDescription", func(peer *testpeer.Conn) {
			_ = peer.RowDescription(selectColumns())
		}, false, true},
		{"unexpected message", func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		}, false, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			physical := queryCovDrainConn(t, testCase.respond)
			reachedReady, err := physical.drainCurrentResult()
			if testCase.wantErr != (err != nil) {
				t.Fatalf("error = %v, wantErr %v", err, testCase.wantErr)
			}
			if reachedReady != testCase.wantReady {
				t.Errorf("reachedReady = %v, want %v", reachedReady, testCase.wantReady)
			}
		})
	}
}

func TestStatementCovPrepareRejections(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{}).Prepare("SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("Prepare on a retired connection = %v, want ErrBadConn", err)
	}
	if _, err := (&conn{}).PrepareContext(ctx, "SELECT 1"); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("PrepareContext on a retired connection = %v, want ErrBadConn", err)
	}
	if _, err := (&conn{netConn: queryCovNetConn{}}).PrepareContext(ctx, "SELECT $1 ?"); err == nil {
		t.Error("PrepareContext accepted mixed placeholders")
	}

	noticing := &conn{netConn: queryCovNetConn{}}
	noticing.inNotice.Store(1)
	if _, err := noticing.PrepareContext(ctx, "SELECT 1"); !errors.Is(err, errNoticeReentry) {
		t.Errorf("PrepareContext from a notice handler = %v, want errNoticeReentry", err)
	}

	// A small batch fails on the flush, a batch larger than the writer buffer
	// fails on the buffered write.
	writeFailure := func(t *testing.T, query string) {
		t.Helper()
		c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
		if _, err := c.PrepareContext(ctx, query); err == nil {
			t.Fatalf("PrepareContext(%d bytes) succeeded although the send failed", len(query))
		}
	}
	t.Run("flush failure", func(t *testing.T) { writeFailure(t, "SELECT 1") })
	t.Run("buffered write failure", func(t *testing.T) {
		writeFailure(t, "SELECT '"+strings.Repeat("x", 6000)+"'")
	})
}

func TestStatementCovReadPreparedBranches(t *testing.T) {
	t.Run("notice then success", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.NoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{23}))
			_ = peer.WriteMessage(wire.MsgNoData, nil)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		})
		oids, columns, err := physical.readPrepared()
		if err != nil {
			t.Fatalf("readPrepared: %v", err)
		}
		if len(oids) != 1 || oids[0] != 23 || columns != nil {
			t.Errorf("readPrepared = %v,%v, want [23],nil", oids, columns)
		}
	})

	t.Run("malformed async parameter", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
		})
		if _, _, err := physical.readPrepared(); err == nil {
			t.Error("readPrepared accepted a malformed ParameterStatus")
		}
	})

	t.Run("read failure", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.Close()
		})
		if _, _, err := physical.readPrepared(); err == nil {
			t.Error("readPrepared succeeded after the peer closed the connection")
		}
	})

	t.Run("malformed RowDescription", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
		})
		if _, _, err := physical.readPrepared(); err == nil {
			t.Error("readPrepared accepted a malformed RowDescription")
		}
	})

	t.Run("malformed ParameterDescription", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgParameterDescription, []byte{0x00, 0x02})
		})
		if _, _, err := physical.readPrepared(); err == nil {
			t.Error("readPrepared accepted a malformed ParameterDescription")
		}
	})

	t.Run("invalid transaction status", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription(nil))
			_ = peer.WriteMessage(wire.MsgNoData, nil)
			_ = peer.WriteMessage(wire.MsgReadyForQuery, []byte{'X'})
		})
		if _, _, err := physical.readPrepared(); err == nil {
			t.Error("readPrepared accepted an invalid transaction status")
		}
	})

	t.Run("unexpected message", func(t *testing.T) {
		physical := queryCovDrainConn(t, func(peer *testpeer.Conn) {
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
		})
		if _, _, err := physical.readPrepared(); err == nil || !strings.Contains(err.Error(), "unexpected message") {
			t.Errorf("readPrepared error = %v, want an unexpected-message failure", err)
		}
	})
}

func TestStatementCovCloseBranches(t *testing.T) {
	t.Run("already closed", func(t *testing.T) {
		if err := (&stmt{closed: true}).Close(); err != nil {
			t.Errorf("Close on a closed statement = %v, want nil", err)
		}
	})

	t.Run("begin error is ignored", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}}
		c.inNotice.Store(1)
		if err := (&stmt{conn: c}).Close(); err != nil {
			t.Errorf("Close from a notice handler = %v, want nil", err)
		}
	})

	t.Run("send failure", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
		if err := (&stmt{conn: c, name: "kb_stmt_0"}).Close(); err == nil {
			t.Error("Close succeeded although the send failed")
		}
	})

	t.Run("drain failure retires", func(t *testing.T) {
		srv := testpeer.Start(t, func(peer *testpeer.Conn) {
			if !startupOK(peer) {
				return
			}
			if _, ok := expectMessage(peer, wire.MsgClose); !ok {
				return
			}
			if _, ok := expectMessage(peer, wire.MsgSync); !ok {
				return
			}
			_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{1, 2, 3})
			waitTerminate(peer)
		})
		physical, err := connectPeer(t, srv, "")
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if err := (&stmt{conn: physical, name: "kb_stmt_0"}).Close(); err == nil {
			t.Error("Close succeeded although the drain failed")
		}
		if physical.netConn != nil {
			t.Error("a failed Close did not retire the connection")
		}
	})
}

func TestStatementCovLegacyMethods(t *testing.T) {
	prepared := &stmt{conn: &conn{}}
	if _, err := prepared.Exec(nil); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("Exec on a retired connection = %v, want ErrBadConn", err)
	}
	if _, err := prepared.Query(nil); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("Query on a retired connection = %v, want ErrBadConn", err)
	}
}

func TestStatementCovExecContextOutputsPath(t *testing.T) {
	out, err := newOutArgument(sql.Out{Dest: new(int64)})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	prepared := &stmt{conn: &conn{mode: ModePG}}
	if _, err := prepared.ExecContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: out}}); err == nil ||
		!strings.Contains(err.Error(), "CALL") {
		t.Fatalf("ExecContext with sql.Out on a non-CALL statement = %v, want the CALL-only failure", err)
	}
}

func TestStatementCovExecContextFailures(t *testing.T) {
	ctx := context.Background()
	oneValue := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
	unsupported := []driver.NamedValue{{Ordinal: 1, Value: struct{}{}}}
	twoValues := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}, {Ordinal: 2, Value: int64(2)}}

	t.Run("bind values error", func(t *testing.T) {
		prepared := &stmt{conn: &conn{}, plan: placeholderPlan{args: 1}, paramOIDs: []uint32{23}}
		if _, err := prepared.ExecContext(ctx, twoValues); err == nil {
			t.Fatal("ExecContext accepted two arguments for a one-argument plan")
		}
	})

	t.Run("generated encode error", func(t *testing.T) {
		prepared := &stmt{
			conn:           &conn{},
			plan:           placeholderPlan{args: 1},
			paramOIDs:      []uint32{23},
			generatedQuery: "INSERT INTO t VALUES ($1) RETURNING id",
		}
		if _, err := prepared.ExecContext(ctx, unsupported); err == nil {
			t.Fatal("ExecContext accepted an unsupported parameter type")
		}
	})

	t.Run("generated begin error", func(t *testing.T) {
		prepared := &stmt{
			conn:           &conn{},
			plan:           placeholderPlan{args: 1},
			paramOIDs:      []uint32{23},
			generatedQuery: "INSERT INTO t VALUES ($1) RETURNING id",
		}
		if _, err := prepared.ExecContext(ctx, oneValue); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("ExecContext error = %v, want ErrBadConn", err)
		}
	})

	t.Run("generated send failure", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
		prepared := &stmt{
			conn:           c,
			plan:           placeholderPlan{args: 1},
			paramOIDs:      []uint32{23},
			generatedQuery: "INSERT INTO t VALUES ($1) RETURNING id",
		}
		if _, err := prepared.ExecContext(ctx, oneValue); err == nil {
			t.Fatal("ExecContext succeeded although the send failed")
		}
	})

	t.Run("begin error", func(t *testing.T) {
		prepared := &stmt{conn: &conn{}, plan: placeholderPlan{args: 1}, paramOIDs: []uint32{23}}
		if _, err := prepared.ExecContext(ctx, oneValue); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("ExecContext error = %v, want ErrBadConn", err)
		}
	})

	t.Run("send failure", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
		prepared := &stmt{conn: c, name: "kb_stmt_0", plan: placeholderPlan{args: 1}, paramOIDs: []uint32{23}}
		if _, err := prepared.ExecContext(ctx, oneValue); err == nil {
			t.Fatal("ExecContext succeeded although the send failed")
		}
	})

	t.Run("malformed CommandComplete", func(t *testing.T) {
		srv := testpeer.Start(t, func(peer *testpeer.Conn) {
			if !startupOK(peer) {
				return
			}
			if !drainUntilSync(peer) {
				return
			}
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgBindComplete, nil)
			_ = peer.WriteMessage(wire.MsgCommandComplete, []byte("UPDATE"))
			waitTerminate(peer)
		})
		physical, err := connectPeer(t, srv, "")
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		prepared := &stmt{conn: physical, name: "kb_stmt_0"}
		if _, err := prepared.ExecContext(ctx, nil); err == nil {
			t.Fatal("ExecContext accepted a malformed CommandComplete")
		}
	})
}

func TestStatementCovQueryContextFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("bind values error", func(t *testing.T) {
		prepared := &stmt{conn: &conn{}, plan: placeholderPlan{args: 1}, paramOIDs: []uint32{23}}
		if _, err := prepared.QueryContext(ctx, nil); err == nil {
			t.Fatal("QueryContext accepted no arguments for a one-argument plan")
		}
	})

	t.Run("parameter encode error", func(t *testing.T) {
		prepared := &stmt{conn: &conn{}, plan: placeholderPlan{args: 1}, paramOIDs: []uint32{23}}
		args := []driver.NamedValue{{Ordinal: 1, Value: struct{}{}}}
		if _, err := prepared.QueryContext(ctx, args); err == nil {
			t.Fatal("QueryContext accepted an unsupported parameter type")
		}
	})

	t.Run("send failure", func(t *testing.T) {
		c := &conn{netConn: queryCovNetConn{}, writer: wire.NewWriter(queryCovErrWriter{})}
		prepared := &stmt{conn: c, name: "kb_stmt_0"}
		if _, err := prepared.QueryContext(ctx, nil); err == nil {
			t.Fatal("QueryContext succeeded although the send failed")
		}
	})

	t.Run("malformed RowDescription", func(t *testing.T) {
		srv := testpeer.Start(t, func(peer *testpeer.Conn) {
			if !startupOK(peer) {
				return
			}
			if !drainUntilSync(peer) {
				return
			}
			_ = peer.WriteMessage(wire.MsgParseComplete, nil)
			_ = peer.WriteMessage(wire.MsgBindComplete, nil)
			_ = peer.WriteMessage(wire.MsgRowDescription, []byte{0x00, 0x02})
			waitTerminate(peer)
		})
		physical, err := connectPeer(t, srv, "")
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		prepared := &stmt{conn: physical, name: "kb_stmt_0"}
		if _, err := prepared.QueryContext(ctx, nil); err == nil {
			t.Fatal("QueryContext accepted a malformed RowDescription")
		}
	})
}

func TestStatementCovBindValuesMismatch(t *testing.T) {
	prepared := &stmt{
		conn:      &conn{},
		plan:      placeholderPlan{args: -1},
		paramOIDs: []uint32{23},
	}
	args := []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
		{Ordinal: 2, Value: int64(2)},
	}
	if _, err := prepared.bindValues(args); err == nil ||
		!strings.Contains(err.Error(), "expects 1 parameters, got 2") {
		t.Fatalf("bindValues error = %v, want the server-parameter-count mismatch", err)
	}
}

func TestStatementCovResultFormatsMixed(t *testing.T) {
	const unknownOID = uint32(999999)
	var statementName string
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		name, _, _, err := wire.DecodeParse(payload)
		if err != nil {
			peer.Errorf("DecodeParse: %v", err)
			return
		}
		statementName = name
		if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{23}))
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "n", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
			{Name: "u", TypeOID: unknownOID, TypeLen: 4, TypeMod: -1, Format: 0},
		})
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !closeStatement(peer, name) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT $1, u")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	want := []int16{1, 0}
	if len(statement.resultFormats) != len(want) {
		t.Fatalf("resultFormats = %v, want %v", statement.resultFormats, want)
	}
	for i := range want {
		if statement.resultFormats[i] != want[i] {
			t.Errorf("resultFormats = %v, want %v", statement.resultFormats, want)
		}
	}
	if statementName == "" {
		t.Error("statement name was empty")
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
}

func TestStatementCovCheckNamedValueOutError(t *testing.T) {
	c := &conn{}
	argument := driver.NamedValue{Ordinal: 1, Value: sql.Out{Dest: 7}}
	if err := c.CheckNamedValue(&argument); err == nil ||
		!strings.Contains(err.Error(), "sql.Out.Dest") {
		t.Fatalf("CheckNamedValue error = %v, want the non-pointer Dest refusal", err)
	}
}
