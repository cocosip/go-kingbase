package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

const testBeginSQL = "BEGIN"

func startTransactionPeer(t *testing.T, beginSQL, completeTag string) *testpeer.Server {
	t.Helper()
	return testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		sql, err := wire.DecodeQuery(payload)
		if err != nil || sql != beginSQL {
			peer.Errorf("BEGIN statement = %q, err %v, want %q", sql, err, beginSQL)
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
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.CommandComplete(completeTag); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})
}

func TestBeginStatementModeKeywords(t *testing.T) {
	cases := []struct {
		mode CompatibilityMode
		want string
	}{
		{ModePG, testBeginSQL},
		{ModeOracle, testBeginSQL},
		{ModeMySQL, testBeginSQL},
		{ModeSQLServer, "BEGIN TRANSACTION"},
	}
	for _, testCase := range cases {
		got, err := beginStatement(testCase.mode, driver.TxOptions{})
		if err != nil || got != testCase.want {
			t.Errorf("beginStatement(%s) = %q, %v, want %q", testCase.mode, got, err, testCase.want)
		}
	}
	got, err := beginStatement(ModeSQLServer, driver.TxOptions{
		Isolation: driver.IsolationLevel(sql.LevelSerializable),
		ReadOnly:  true,
	})
	if err != nil || got != "BEGIN TRANSACTION ISOLATION LEVEL SERIALIZABLE READ ONLY" {
		t.Errorf("SQLServer begin options = %q, %v", got, err)
	}
}

func TestBeginCommit(t *testing.T) {
	srv := startTransactionPeer(t, testBeginSQL, "COMMIT")
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if physical.txStatus != wire.StatusInTransaction {
		t.Fatalf("txStatus = %q, want in-transaction", physical.txStatus)
	}
	if err := txn.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if physical.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q after commit, want idle", physical.txStatus)
	}
	_ = physical.Close()
}

// TestCommitHonorsTransactionContext proves the context supplied to BeginTx
// bounds COMMIT even though database/sql's driver.Tx.Commit has no context
// parameter: cancellation aborts the blocked commit and retires the session.
func TestCommitHonorsTransactionContext(t *testing.T) {
	cancelled := make(chan struct{})
	commitSeen := make(chan struct{})
	var cancelOnce sync.Once
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != testBeginSQL {
			peer.Errorf("BEGIN statement = %q, err %v", sql, err)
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
		payload, ok = expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != "COMMIT" {
			peer.Errorf("COMMIT statement = %q, err %v", sql, err)
			return
		}
		close(commitSeen)
		select {
		case <-cancelled:
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: "ERROR"},
				wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
				wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement due to user request"},
			)
			_ = peer.ReadyForQuery(wire.StatusIdle)
		case <-time.After(3 * time.Second):
			peer.Errorf("no cancel request arrived for COMMIT")
		}
		waitTerminate(peer)
	})
	srv.OnCancel(func(_, _ uint32) {
		cancelOnce.Do(func() { close(cancelled) })
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	txn, err := physical.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- txn.Commit() }()
	select {
	case <-commitSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("peer never received COMMIT")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled COMMIT succeeded")
		}
		var serverErr *Error
		if !errors.As(err, &serverErr) || serverErr.Code != "57014" {
			t.Fatalf("Commit error = %v, want cancel SQLSTATE 57014", err)
		}
	case <-time.After(cancelSyncTimeout + time.Second):
		t.Fatal("Commit ignored the transaction context cancellation")
	}
	if physical.netConn != nil {
		t.Error("connection was not retired after a cancelled COMMIT")
	}
	_ = physical.Close()
}

// TestCommitWithCanceledContextRetiresWithoutSending proves an already-canceled
// transaction context refuses to send COMMIT at all and retires the session.
func TestCommitWithCanceledContextRetiresWithoutSending(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if sql, err := wire.DecodeQuery(payload); err != nil || sql != testBeginSQL {
			peer.Errorf("BEGIN statement = %q, err %v", sql, err)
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
		// Any COMMIT from the client arrives here; a correct client retires the
		// socket without sending one.
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	txn, err := physical.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	cancel()
	if err := txn.Commit(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit error = %v, want context.Canceled", err)
	}
	if physical.netConn != nil {
		t.Error("connection was not retired after a canceled context commit")
	}
	_ = physical.Close()
}

// TestCommitRolledBackTransactionReportsError covers the server's answer to a
// COMMIT inside an aborted transaction: the completion tag is ROLLBACK, so the
// caller must learn that nothing was committed instead of seeing success.
func TestCommitRolledBackTransactionReportsError(t *testing.T) {
	srv := startTransactionPeer(t, testBeginSQL, "ROLLBACK")
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := txn.Commit(); !errors.Is(err, ErrTransactionRolledBack) {
		t.Errorf("Commit error = %v, want ErrTransactionRolledBack", err)
	}
	_ = physical.Close()
}

func TestBeginRollback(t *testing.T) {
	srv := startTransactionPeer(t, testBeginSQL, "ROLLBACK")
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := txn.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if physical.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q after rollback, want idle", physical.txStatus)
	}
	_ = physical.Close()
}

// TestRollbackAfterCanceledContextStillRollsBack keeps detached cleanup: a
// context cancellation must not make driver.Tx.Rollback skip the server abort.
func TestRollbackAfterCanceledContextStillRollsBack(t *testing.T) {
	srv := startTransactionPeer(t, testBeginSQL, "ROLLBACK")
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	txn, err := physical.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	cancel()
	if err := txn.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if physical.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q after rollback, want idle", physical.txStatus)
	}
	_ = physical.Close()
}

func TestBeginTxOptions(t *testing.T) {
	cases := []struct {
		name string
		opts driver.TxOptions
		sql  string
	}{
		{name: "default", opts: driver.TxOptions{}, sql: testBeginSQL},
		{name: "read committed", opts: driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted)}, sql: "BEGIN ISOLATION LEVEL READ COMMITTED"},
		{name: "repeatable read", opts: driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelRepeatableRead)}, sql: "BEGIN ISOLATION LEVEL REPEATABLE READ"},
		{name: "serializable read only", opts: driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelSerializable), ReadOnly: true}, sql: "BEGIN ISOLATION LEVEL SERIALIZABLE READ ONLY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startTransactionPeer(t, tc.sql, "COMMIT")
			physical, err := connectPeer(t, srv, "")
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			txn, err := physical.BeginTx(context.Background(), tc.opts)
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			if err := txn.Commit(); err != nil {
				t.Fatalf("Commit: %v", err)
			}
			_ = physical.Close()
		})
	}
}

func TestBeginTxUnsupportedIsolation(t *testing.T) {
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
	_, err = physical.BeginTx(context.Background(), driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelSnapshot)})
	if err == nil || !strings.Contains(err.Error(), "unsupported isolation level") {
		t.Fatalf("error = %v, want unsupported isolation error", err)
	}
	if physical.netConn == nil {
		t.Error("unsupported options retired the connection before sending")
	}
	_ = physical.Close()
}

func TestBeginOnRetiredConnection(t *testing.T) {
	physical := &conn{netConn: nil}
	if _, err := physical.BeginTx(context.Background(), driver.TxOptions{}); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("error = %v, want driver.ErrBadConn", err)
	}
}

func TestBeginWhileActiveRejected(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	physical := &conn{netConn: client, txStatus: wire.StatusInTransaction}
	_, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err == nil || !strings.Contains(err.Error(), "already in progress") {
		t.Fatalf("error = %v, want existing-transaction error", err)
	}
}

func TestCommitOnRetiredConnection(t *testing.T) {
	physical := &conn{}
	if err := physical.finishTransaction(context.Background(), "COMMIT"); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("Commit error = %v, want driver.ErrBadConn", err)
	}
}

func TestTransactionVerbFollowsMode(t *testing.T) {
	for _, mode := range []CompatibilityMode{ModeAuto, ModePG, ModeOracle, ModeMySQL} {
		if got := transactionVerb(mode, "COMMIT"); got != "COMMIT" {
			t.Errorf("%s commit verb = %q, want COMMIT", mode, got)
		}
	}
	if got := transactionVerb(ModeSQLServer, "COMMIT"); got != "COMMIT TRANSACTION" {
		t.Errorf("SQLServer commit verb = %q", got)
	}
	if got := transactionVerb(ModeSQLServer, "ROLLBACK"); got != "ROLLBACK TRANSACTION" {
		t.Errorf("SQLServer rollback verb = %q", got)
	}
}

// TestSQLServerTransactionVerbs pins the mode-specific terminal verbs on the
// wire; the live listener rejects a bare COMMIT/ROLLBACK in this mode.
func TestSQLServerTransactionVerbs(t *testing.T) {
	want := []string{"BEGIN TRANSACTION", "COMMIT TRANSACTION", "BEGIN TRANSACTION", "ROLLBACK TRANSACTION"}
	tags := []string{"BEGIN", "COMMIT", "BEGIN", "ROLLBACK"}
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		peer.SetModeReport(ModeSQLServer.String())
		if !startupOK(peer) {
			return
		}
		for i, statement := range want {
			payload, ok := expectMessage(peer, wire.MsgQuery)
			if !ok {
				return
			}
			sql, err := wire.DecodeQuery(payload)
			if err != nil || sql != statement {
				peer.Errorf("statement %d = %q, err %v, want %q", i, sql, err, statement)
				return
			}
			status := byte(wire.StatusInTransaction)
			if i%2 == 1 {
				status = byte(wire.StatusIdle)
			}
			if err := peer.CommandComplete(tags[i]); err != nil {
				peer.Errorf("CommandComplete: %v", err)
				return
			}
			if err := peer.ReadyForQuery(status); err != nil {
				peer.Errorf("ReadyForQuery: %v", err)
				return
			}
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	if physical.mode != ModeSQLServer {
		t.Fatalf("mode = %s, want sqlserver", physical.mode)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	txn, err = physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx 2: %v", err)
	}
	if err := txn.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
}

func TestBeginUsesDefaultOptions(t *testing.T) {
	srv := startTransactionPeer(t, testBeginSQL, "ROLLBACK")
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := txn.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	_ = physical.Close()
}

func TestBeginTxExecFailure(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "25001"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "cannot begin"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.BeginTx(context.Background(), driver.TxOptions{}); err == nil ||
		!strings.Contains(err.Error(), "cannot begin") {
		t.Fatalf("BeginTx = %v, want the server error", err)
	}
	_ = physical.Close()
}

func TestBeginTxServerStaysIdle(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.CommandComplete(testBeginSQL)
		_ = peer.ReadyForQuery(wire.StatusIdle)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.BeginTx(context.Background(), driver.TxOptions{}); err == nil ||
		!strings.Contains(err.Error(), "did not enter a transaction") {
		t.Fatalf("BeginTx = %v, want a did-not-enter error", err)
	}
	if physical.netConn != nil {
		t.Fatal("BeginTx left a connection whose transaction state is unknown")
	}
}

func TestFinishTransactionExecFailure(t *testing.T) {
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
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "25P02"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "commit failed"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := txn.Commit(); err == nil || !strings.Contains(err.Error(), "commit failed") {
		t.Fatalf("Commit = %v, want the server error", err)
	}
	_ = physical.Close()
}

func TestFinishTransactionServerStaysInTransaction(t *testing.T) {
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
		_ = peer.CommandComplete("COMMIT")
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	txn, err := physical.BeginTx(context.Background(), driver.TxOptions{})
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	if err := txn.Commit(); err == nil || !strings.Contains(err.Error(), "did not close") {
		t.Fatalf("Commit = %v, want a did-not-close error", err)
	}
	if physical.netConn != nil {
		t.Fatal("a commit that did not close the transaction left the connection reusable")
	}
}

func TestBeginStatementReadUncommitted(t *testing.T) {
	got, err := beginStatement(ModePG, driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadUncommitted)})
	if err != nil || got != "BEGIN ISOLATION LEVEL READ UNCOMMITTED" {
		t.Fatalf("beginStatement(read uncommitted) = %q, %v", got, err)
	}
}
