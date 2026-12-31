package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func TestResetSessionRollsBack(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete(testBeginSQL); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusInTransaction); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		sql, err := wire.DecodeQuery(payload)
		if err != nil || sql != "ROLLBACK" {
			peer.Errorf("reset query = %q, err %v, want ROLLBACK", sql, err)
			return
		}
		if err := peer.CommandComplete("ROLLBACK"); err != nil {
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
	if _, err := physical.ExecContext(context.Background(), testBeginSQL, nil); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if physical.txStatus != wire.StatusInTransaction {
		t.Fatalf("txStatus = %q, want in-transaction", physical.txStatus)
	}
	if err := physical.ResetSession(context.Background()); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}
	if physical.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q after reset, want idle", physical.txStatus)
	}
	_ = physical.Close()
}

func TestResetSessionKeepsPreparedStatements(t *testing.T) {
	const query = "UPDATE t SET x = $1"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, query, []uint32{23}) {
			return
		}
		// BEGIN opens a transaction, then a checkout reset rolls it back.
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != testBeginSQL {
			peer.Errorf("query = %q, err %v, want BEGIN", sql, err)
			return
		}
		_ = peer.CommandComplete(testBeginSQL)
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
		if !expectSimpleQuery(peer) {
			return
		}
		// The server-side statement survived the rollback and must be reusable.
		if !readBind(peer, "kb_stmt_0", []string{"7"}, false, nil) {
			return
		}
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.CommandComplete("UPDATE 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := physical.ExecContext(context.Background(), testBeginSQL, nil); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := physical.ResetSession(context.Background()); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}
	if _, err := statement.ExecContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: int64(7)}}); err != nil {
		t.Fatalf("statement reuse after reset: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// TestResetSessionRestoresDirtySessionState proves a statement that changed
// session state triggers the checkout baseline reset, and that the reset keeps
// the connection idle and reusable.
func TestResetSessionRestoresDirtySessionState(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != "SET search_path TO app" {
			peer.Errorf("set query = %q, err %v", sql, err)
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)

		payload, ok = expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != sessionResetSQL {
			peer.Errorf("reset query = %q, err %v, want %q", sql, err, sessionResetSQL)
			return
		}
		for _, tag := range []string{"SET", "SET", "SET", "SET"} {
			_ = peer.CommandComplete(tag)
		}
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "pg_advisory_unlock_all", TypeOID: 16, TypeLen: 1, TypeMod: -1, Format: 0},
		})
		_ = peer.DataRow([][]byte{[]byte("t")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.CommandComplete("SET")
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	if _, err := physical.ExecContext(context.Background(), "SET search_path TO app", nil); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if !physical.sessionDirty.Load() {
		t.Fatal("a SET statement did not mark the session dirty")
	}
	if err := physical.ResetSession(context.Background()); err != nil {
		t.Fatalf("ResetSession: %v", err)
	}
	if physical.sessionDirty.Load() {
		t.Error("a successful reset left the session dirty")
	}
	if physical.netConn == nil || physical.txStatus != wire.StatusIdle {
		t.Error("a successful reset left the connection unusable")
	}
}

// TestSessionStateChangingSQL pins which statements mark a connection for the
// checkout reset.
func TestSessionStateChangingSQL(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"SET search_path TO app", true},
		{"reset all", true},
		{"DISCARD TEMP", true},
		{"LISTEN orders_changed", true},
		{"UNLISTEN *", true},
		{"DECLARE c CURSOR FOR SELECT 1", true},
		{"CLOSE c", true},
		{"PREPARE p AS SELECT 1", true},
		{"DEALLOCATE p", true},
		{"CREATE TEMP TABLE t (id int)", true},
		{"CREATE TEMPORARY TABLE t (id int)", true},
		{"CREATE GLOBAL TEMPORARY TABLE t (id int)", true},
		{"CREATE LOCAL TEMP TABLE t (id int)", true},
		{"CREATE OR REPLACE TEMP VIEW v AS SELECT 1", true},
		{"CREATE TABLE temp (id int)", false},
		{"SELECT set_config('search_path', 'app', false)", true},
		{"SELECT pg_advisory_lock(42)", true},
		{"SELECT pg_advisory_lock_shared(42)", true},
		{"SELECT pg_try_advisory_lock(42)", true},
		{"SELECT pg_try_advisory_lock_shared(42)", true},
		{"SELECT 1", false},
		{"INSERT INTO t VALUES (1)", false},
		{"UPDATE t SET x = 1", false},
		{"SELECT close FROM t", false},
		{"SELECT 'SET search_path TO app'", false},
		{"BEGIN; SET search_path TO app", true},
		{"SELECT 1; CREATE TEMP TABLE t (id int)", true},
		{"SELECT 1 -- note\r; SET search_path TO app", true},
		{"COPY t FROM STDIN", false},
		{"", false},
		{"SELECT 'unterminated", false},
		{`CREATE "TEMP" TABLE t (id int)`, false},
		{"CREATE OR", false},
	} {
		if got := sessionStateChangingSQL(tc.query); got != tc.want {
			t.Errorf("sessionStateChangingSQL(%q) = %t, want %t", tc.query, got, tc.want)
		}
	}
}

// TestSessionDropsPreparedStatements pins the statements that remove the
// server-side handles the driver caches: DEALLOCATE ALL and DISCARD ALL.
func TestSessionDropsPreparedStatements(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  bool
	}{
		{"DEALLOCATE ALL", true},
		{"deallocate prepare all", true},
		{"DISCARD ALL", true},
		{"DEALLOCATE p", false},
		{"DISCARD PLANS", false},
		{"SELECT 1; DEALLOCATE ALL", true},
		{"SELECT 'DISCARD ALL'", false},
		{"SELECT 'unterminated", false},
	} {
		if got := sessionDropsPreparedStatements(tc.query); got != tc.want {
			t.Errorf("sessionDropsPreparedStatements(%q) = %t, want %t", tc.query, got, tc.want)
		}
	}
}

// TestResetSessionRetiresOnResetFailure proves a reset that the server rejects
// retires the session instead of pooling an unrestored connection.
func TestResetSessionRetiresOnResetFailure(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: "ERROR"},
			wire.ErrorField{Code: wire.ErrorCode, Value: "42501"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "permission denied"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "SET search_path TO app", nil); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession = %v, want ErrBadConn", err)
	}
	if physical.netConn != nil {
		t.Error("a failed reset left the connection reusable")
	}
}

// TestResetSessionRetiresOnDrainFailure proves a reset whose response ends
// prematurely retires the session instead of returning it to the pool.
func TestResetSessionRetiresOnDrainFailure(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "pg_advisory_unlock_all", TypeOID: 16, TypeLen: 1, TypeMod: -1, Format: 0},
		})
		// A truncated DataRow payload fails the row decode instead of ending the
		// result cleanly.
		_ = peer.WriteMessage(wire.MsgDataRow, []byte{0xff, 0x00})
		_ = peer.ReadyForQuery(wire.StatusIdle)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "SET search_path TO app", nil); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession = %v, want ErrBadConn", err)
	}
	if physical.netConn != nil {
		t.Error("a prematurely ended reset left the connection reusable")
	}
}

// TestResetSessionRetiresWhenStillInTransaction proves a reset that leaves the
// session in a transaction retires it.
func TestResetSessionRetiresWhenStillInTransaction(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "SET search_path TO app", nil); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession = %v, want ErrBadConn", err)
	}
	if physical.netConn != nil {
		t.Error("a reset that stayed in a transaction left the connection reusable")
	}
}

func TestResetSessionRetiresRetiredConnection(t *testing.T) {
	physical := &conn{cfg: &Config{User: testUser}}
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("error = %v, want driver.ErrBadConn", err)
	}
}

func TestResetSessionIdleIsNoop(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	physical := &conn{netConn: client, txStatus: wire.StatusIdle}
	if err := physical.ResetSession(context.Background()); err != nil {
		t.Fatalf("ResetSession on idle connection: %v", err)
	}
}

// TestResetSessionBoundsStalledRollback proves the checkout reset returns on its
// own cleanup ceiling even when the server never answers, so a wedged session
// cannot block a pool checkout forever (architecture §19).
func TestResetSessionBoundsStalledRollback(t *testing.T) {
	if resetCleanupCeiling > 10*time.Second {
		t.Fatalf("resetCleanupCeiling = %v, want the documented 5 seconds or less", resetCleanupCeiling)
	}
	release := make(chan struct{})
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete(testBeginSQL)
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
		// Read the ROLLBACK but never answer it: the reset must bound itself.
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		<-release
		waitTerminate(peer)
	})
	defer close(release)
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), testBeginSQL, nil); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	start := time.Now()
	err = physical.ResetSession(context.Background())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("ResetSession on a stalled peer returned nil")
	}
	if elapsed > resetCleanupCeiling+2*time.Second {
		t.Fatalf("ResetSession took %v, want it bounded by %v", elapsed, resetCleanupCeiling)
	}
	if physical.netConn != nil {
		t.Error("a reset that could not be completed must retire the connection")
	}
}

// TestResetSessionReportsBadConn proves a failed reset retires the connection
// instead of returning an error database/sql would ignore.
func TestResetSessionReportsBadConn(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "25P02"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "current transaction is aborted"},
		)
		_ = peer.ReadyForQuery(wire.StatusFailedTransaction)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	physical.txStatus = wire.StatusInTransaction
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession error = %v, want ErrBadConn", err)
	}
	if physical.netConn != nil {
		t.Error("connection was not retired after a failed reset")
	}
}

// TestResetSessionStaysInTransaction proves a rollback that leaves the session
// non-idle retires the connection instead of pooling it.
func TestResetSessionStaysInTransaction(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete(testBeginSQL)
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete("ROLLBACK")
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), testBeginSQL, nil); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if err := physical.ResetSession(context.Background()); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ResetSession = %v, want driver.ErrBadConn", err)
	}
	if physical.netConn != nil {
		t.Fatal("a reset that left the transaction open did not retire the connection")
	}
}
