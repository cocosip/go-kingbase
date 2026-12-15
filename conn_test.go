package kingbase

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/auth"
	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func peerConfig(t *testing.T, srv *testpeer.Server, extra string) *Config {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("split peer address: %v", err)
	}
	dsn := "host=" + host + " port=" + port + " user=alice dbname=tenant sslmode=disable " + extra
	cfg, err := ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig(%q): %v", dsn, err)
	}
	return cfg
}

func connectPeer(t *testing.T, srv *testpeer.Server, extra string) (*conn, error) {
	t.Helper()
	connector := &Connector{cfg: peerConfig(t, srv, extra)}
	physical, err := connector.Connect(context.Background())
	if err != nil {
		return nil, err
	}
	physicalConn, ok := physical.(*conn)
	if !ok {
		t.Fatalf("Connect returned %T, want *conn", physical)
	}
	// Close before the peer's own cleanup so the script sees the client's
	// Terminate instead of a socket torn down underneath it.
	t.Cleanup(func() {
		_ = physicalConn.Close()
	})
	return physicalConn, nil
}

func startupParam(params [][2]string, name string) string {
	for _, param := range params {
		if param[0] == name {
			return param[1]
		}
	}
	return ""
}

func TestConnectCleartextAuth(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		params, err := peer.ReadStartup()
		if err != nil {
			peer.Errorf("ReadStartup: %v", err)
			return
		}
		if user := startupParam(params, "user"); user != testUser {
			peer.Errorf("startup user = %q, want alice", user)
		}
		if database := startupParam(params, "database"); database != testDatabase {
			peer.Errorf("startup database = %q, want tenant", database)
		}
		if encoding := startupParam(params, startupEncoding); encoding != encodingUTF8 {
			peer.Errorf("startup client_encoding = %q, want UTF8", encoding)
		}
		if err := peer.AuthenticateCleartext("secret"); err != nil {
			peer.Errorf("AuthenticateCleartext: %v", err)
			return
		}
		if err := peer.StartupOK([][2]string{
			{startupEncoding, encodingUTF8},
			{"server_version", testServerVersionText},
			{testDatabaseMode, "oracle"},
		}); err != nil {
			peer.Errorf("StartupOK: %v", err)
			return
		}
		typ, _, err := peer.ReadMessage()
		if err != nil {
			peer.Errorf("expected Terminate, got error: %v", err)
			return
		}
		if typ != wire.MsgTerminate {
			peer.Errorf("message after startup = %q, want Terminate", typ)
		}
	})

	physical, err := connectPeer(t, srv, "password=secret")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if physical.cfg.User != testUser || physical.cfg.Database != testDatabase {
		t.Errorf("connected as %s/%s", physical.cfg.User, physical.cfg.Database)
	}
	if physical.params["server_version"] != testServerVersionText || physical.params[testDatabaseMode] != "oracle" {
		t.Errorf("startup parameters = %v, want server_version and database_mode", physical.params)
	}
	if physical.backendPID != 4242 || physical.backendSecret != 9876 {
		t.Errorf("backend key data = %d/%d, want 4242/9876", physical.backendPID, physical.backendSecret)
	}
	if physical.txStatus != wire.StatusIdle {
		t.Errorf("txStatus = %q, want idle", physical.txStatus)
	}
	if err := physical.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestConnectMD5Auth(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			peer.Errorf("ReadStartup: %v", err)
			return
		}
		if err := peer.AuthenticateMD5("alice", "secret"); err != nil {
			peer.Errorf("AuthenticateMD5: %v", err)
			return
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "password=secret")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = physical.Close()
}

func TestConnectStartupParameters(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		params, err := peer.ReadStartup()
		if err != nil {
			peer.Errorf("ReadStartup: %v", err)
			return
		}
		if name := startupParam(params, "application_name"); name != "svc" {
			peer.Errorf("application_name = %q, want svc", name)
		}
		if options := startupParam(params, "options"); options != "-c search_path=x" {
			peer.Errorf("options = %q, want -c search_path=x", options)
		}
		if searchPath := startupParam(params, "search_path"); searchPath != testSearchPath {
			peer.Errorf("search_path = %q, want public", searchPath)
		}
		if dateStyle := startupParam(params, "DateStyle"); dateStyle != "ISO" {
			peer.Errorf("DateStyle = %q, want ISO", dateStyle)
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "application_name=svc options='-c search_path=x' search_path=public")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = physical.Close()
}

func TestConnectErrorResponse(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateAuth},
			wire.ErrorField{Code: wire.ErrorMessage, Value: testAuthFailed},
		)
	})

	_, err := connectPeer(t, srv, "password=wrong")
	if err == nil {
		t.Fatal("Connect succeeded, want authentication error")
	}
	var serverErr *Error
	if !errors.As(err, &serverErr) {
		t.Fatalf("error %v is not a *kingbase.Error", err)
	}
	if serverErr.Code != testSQLStateAuth || serverErr.Severity != testSeverityFatal {
		t.Errorf("server error = %+v, want SQLSTATE 28P01 severity FATAL", serverErr)
	}
	if !strings.Contains(err.Error(), testAuthFailed) {
		t.Errorf("error = %v, want server message", err)
	}
}

func TestConnectUnsupportedAuth(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgAuthentication, wire.AppendInt32(nil, 99))
	})

	_, err := connectPeer(t, srv, "password=secret")
	if err == nil || !strings.Contains(err.Error(), "unsupported authentication request") {
		t.Fatalf("error = %v, want unsupported authentication error", err)
	}
}

func TestConnectTLSNotSupported(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		code, _, err := peer.ReadStartupPacket()
		if err != nil {
			peer.Errorf("ReadStartupPacket: %v", err)
			return
		}
		if code != wire.SSLRequestCode {
			peer.Errorf("startup code = %d, want SSLRequest", code)
			return
		}
		_ = peer.WriteRaw([]byte{'N'})
	})

	connector := &Connector{cfg: peerConfig(t, srv, "sslmode=require")}
	_, err := connector.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not support TLS") {
		t.Fatalf("error = %v, want TLS unsupported error", err)
	}
}

func TestConnectRejectsNonUTF8Encoding(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOK([][2]string{{startupEncoding, "LATIN1"}})
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), startupEncoding) {
		t.Fatalf("error = %v, want unsupported client_encoding error", err)
	}
}

// TestConnectRejectsNonISODateStyle proves a session style the text decoders
// cannot read is rejected at connect instead of failing on the first date.
func TestConnectRejectsNonISODateStyle(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOK([][2]string{{startupEncoding, encodingUTF8}, {dateStyleParameter, "SQL, DMY"}})
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "DateStyle") {
		t.Fatalf("error = %v, want unsupported DateStyle error", err)
	}
}

// TestConnectAcceptsISODateStyle proves the requested ISO style passes startup
// validation.
func TestConnectAcceptsISODateStyle(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOK([][2]string{{startupEncoding, encodingUTF8}, {dateStyleParameter, "ISO, MDY"}})
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = physical.Close()
}

// TestConnectRequiresEncodingReport proves a session that never reports
// client_encoding is refused: the text decoders cannot run under an unverified
// encoding.
func TestConnectRequiresEncodingReport(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOKExact([][2]string{{dateStyleParameter, "ISO"}})
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "did not report client_encoding") {
		t.Fatalf("error = %v, want the missing client_encoding error", err)
	}
}

// TestConnectRequiresDateStyleReport proves a session that never reports
// DateStyle is refused instead of decoding dates under an assumed style.
func TestConnectRequiresDateStyleReport(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOKExact([][2]string{
			{startupEncoding, encodingUTF8},
			{stringLiteralParameter, "on"},
		})
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "did not report DateStyle") {
		t.Fatalf("error = %v, want the missing DateStyle error", err)
	}
}

// TestConnectRequiresStandardStringLiteralsReport proves the literal lexing
// mode is verified rather than assumed when the server omits its report.
func TestConnectRequiresStandardStringLiteralsReport(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.StartupOKExact([][2]string{
			{startupEncoding, encodingUTF8},
			{dateStyleParameter, "ISO"},
		})
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "did not report standard_conforming_strings") {
		t.Fatalf("error = %v, want the missing standard_conforming_strings error", err)
	}
}

// TestConnectRequiresAuthentication proves a startup exchange that never sends
// AuthenticationOk is refused instead of publishing an unauthenticated session.
func TestConnectRequiresAuthentication(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgParameterStatus, wire.EncodeParameterStatus(startupEncoding, encodingUTF8))
		_ = peer.WriteMessage(wire.MsgBackendKeyData, wire.EncodeBackendKeyData(1, 2))
		_ = peer.ReadyForQuery(wire.StatusIdle)
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "without authenticating") {
		t.Fatalf("Connect error = %v, want the missing-authentication error", err)
	}
}

func TestConnectContextDeadline(t *testing.T) {
	// Auth succeeds, then initialization stalls: the caller deadline must
	// bound the whole connect and close the partial connection.
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
		_, _, _ = peer.ReadMessage() // block until the client gives up
	})

	connector := &Connector{cfg: peerConfig(t, srv, "password=secret")}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := connector.Connect(ctx)
	if err == nil {
		t.Fatal("Connect succeeded, want deadline error")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("Connect took %v, want bounded by the context deadline", elapsed)
	}
}

func TestConnectRequiresUser(t *testing.T) {
	connector := &Connector{cfg: &Config{}}
	if _, err := connector.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "user is required") {
		t.Fatalf("error = %v, want user required", err)
	}
}

func TestConnectCancelInterruptsHandshake(t *testing.T) {
	reading := make(chan struct{})
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		close(reading)
		// Block without ever answering the startup exchange.
		_, _, _ = peer.ReadMessage()
	})

	connector := &Connector{cfg: peerConfig(t, srv, "")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-reading
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	_, err := connector.Connect(ctx)
	if err == nil {
		t.Fatal("Connect succeeded, want cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("Connect took %v, want cancellation to interrupt the handshake", elapsed)
	}
}

func TestConnectTimeoutBudget(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_, _, _ = peer.ReadMessage()
	})

	connector := &Connector{cfg: peerConfig(t, srv, "connect_timeout=1")}
	started := time.Now()
	_, err := connector.Connect(context.Background())
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("Connect succeeded, want budget error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
		t.Errorf("Connect took %v, want close to the 1s budget", elapsed)
	}
}

func TestConnectEarlierContextDeadlineWins(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_, _, _ = peer.ReadMessage()
	})

	connector := &Connector{cfg: peerConfig(t, srv, "connect_timeout=30")}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := connector.Connect(ctx)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("Connect took %v, want the context deadline to win", elapsed)
	}
}

func TestConnectClearsHandshakeDeadline(t *testing.T) {
	const responseDelay = 1200 * time.Millisecond
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		time.Sleep(responseDelay)
		if err := peer.CommandComplete("SELECT 0"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "connect_timeout=1")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	// The one-second handshake budget must not leak into command deadlines.
	if _, err := physical.ExecContext(context.Background(), "SELECT 1", nil); err != nil {
		t.Fatalf("Exec after connect: %v", err)
	}
	_ = physical.Close()
}

func TestConnectRejectsNonIdleStartup(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
		_ = peer.WriteMessage(wire.MsgParameterStatus, wire.EncodeParameterStatus(startupEncoding, encodingUTF8))
		_ = peer.WriteMessage(wire.MsgParameterStatus, wire.EncodeParameterStatus(dateStyleParameter, "ISO"))
		_ = peer.WriteMessage(wire.MsgParameterStatus, wire.EncodeParameterStatus(stringLiteralParameter, "on"))
		_ = peer.ReadyForQuery(wire.StatusInTransaction)
	})

	_, err := connectPeer(t, srv, "")
	if err == nil || !strings.Contains(err.Error(), "transaction state") {
		t.Fatalf("error = %v, want non-idle transaction state error", err)
	}
}

func TestConnectClosesSocketOnFailedHandshake(t *testing.T) {
	closed := make(chan struct{})
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.ErrorResponse(wire.ErrorField{Code: wire.ErrorCode, Value: "28000"})
		// The client must not leave the failed physical connection open.
		_, _, _ = peer.ReadMessage()
		close(closed)
	})

	if _, err := connectPeer(t, srv, ""); err == nil {
		t.Fatal("Connect succeeded, want startup error")
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("client did not close the failed connection")
	}
}

func TestServerErrorFullFieldMapping(t *testing.T) {
	fields := []wire.ErrorField{
		{Code: wire.ErrorSeverity, Value: testSeverity},
		{Code: wire.ErrorSeverityNonLocal, Value: testSeverity},
		{Code: wire.ErrorCode, Value: "23505"},
		{Code: wire.ErrorMessage, Value: testDuplicateKey},
		{Code: wire.ErrorDetail, Value: "Key (id)=(1) already exists."},
		{Code: wire.ErrorHint, Value: "choose another key"},
		{Code: wire.ErrorPosition, Value: "42"},
		{Code: wire.ErrorInternalPosition, Value: "7"},
		{Code: wire.ErrorInternalQuery, Value: "INSERT INTO t"},
		{Code: wire.ErrorWhere, Value: "PL/pgSQL function f"},
		{Code: wire.ErrorSchemaName, Value: testSearchPath},
		{Code: wire.ErrorTableName, Value: "t"},
		{Code: wire.ErrorColumnName, Value: "id"},
		{Code: wire.ErrorDataTypeName, Value: "integer"},
		{Code: wire.ErrorConstraintName, Value: "t_pkey"},
		{Code: wire.ErrorFile, Value: "nbtinsert.c"},
		{Code: wire.ErrorLine, Value: "563"},
		{Code: wire.ErrorRoutine, Value: "_bt_check_unique"},
		{Code: 'Z', Value: "extension-value"},
	}
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.ErrorResponse(fields...)
	})

	_, err := connectPeer(t, srv, "")
	var serverErr *Error
	if !errors.As(err, &serverErr) {
		t.Fatalf("error %v is not a *kingbase.Error", err)
	}
	if serverErr.Severity != testSeverity || serverErr.SeverityNonLocal != testSeverity {
		t.Errorf("severity = %q/%q", serverErr.Severity, serverErr.SeverityNonLocal)
	}
	if serverErr.Code != "23505" || serverErr.Detail == "" || serverErr.Hint == "" {
		t.Errorf("code/detail/hint = %q/%q/%q", serverErr.Code, serverErr.Detail, serverErr.Hint)
	}
	if serverErr.Position != 42 || serverErr.InternalPosition != 7 {
		t.Errorf("positions = %d/%d, want 42/7", serverErr.Position, serverErr.InternalPosition)
	}
	if serverErr.SchemaName != testSearchPath || serverErr.TableName != "t" || serverErr.ColumnName != "id" ||
		serverErr.DataTypeName != "integer" || serverErr.ConstraintName != "t_pkey" {
		t.Errorf("object fields = %+v", serverErr)
	}
	if serverErr.File != "nbtinsert.c" || serverErr.Line != "563" || serverErr.Routine != "_bt_check_unique" {
		t.Errorf("source fields = %q/%q/%q", serverErr.File, serverErr.Line, serverErr.Routine)
	}
	if serverErr.Extra['Z'] != "extension-value" {
		t.Errorf("extension field = %q, want extension-value", serverErr.Extra['Z'])
	}
	if !strings.Contains(err.Error(), "23505") {
		t.Errorf("error text = %v, want SQLSTATE", err)
	}
}

func TestConnectUnixSocket(t *testing.T) {
	if runtime.GOOS == testWindows {
		t.Skip("unix sockets are rejected on windows")
	}
	dir := t.TempDir()
	socketPath := filepath.Join(dir, ".s.PGSQL.6543")
	testpeer.StartAt(t, "unix", socketPath, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		waitTerminate(peer)
	})
	dsn := "host=" + dsnValue(dir) + " port=6543 user=" + testUser + " dbname=" + testDatabase + " sslmode=disable"
	cfg, err := ParseConfig(dsn)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if cfg.Network != networkUnix {
		t.Fatalf("network = %q, want unix", cfg.Network)
	}
	connector := &Connector{cfg: cfg}
	physical, err := connector.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect over unix socket: %v", err)
	}
	_ = physical.Close()
}

func TestConnectCancelledContext(t *testing.T) {
	connector := &Connector{cfg: &Config{User: "u", Host: testHost, Port: 1, Network: networkTCP}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := connector.Connect(ctx)
	if err == nil {
		t.Fatal("Connect succeeded with a cancelled context")
	}
}

const testPassword = "s3cret"

func TestConnectSCRAM(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if _, err := peer.AuthenticateSCRAM(testPassword, testpeer.SCRAMOptions{}); err != nil {
			peer.Errorf("AuthenticateSCRAM: %v", err)
			return
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "password="+testPassword)
	if err != nil {
		t.Fatalf("Connect with SCRAM: %v", err)
	}
	_ = physical.Close()
}

// TestConnectSCRAMAppliesSASLprep proves a mapped password is prepared on both
// sides end to end: the soft hyphen is removed before the proof is computed.
func TestConnectSCRAMAppliesSASLprep(t *testing.T) {
	const mappedPassword = "pa\u00adss"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if _, err := peer.AuthenticateSCRAM(mappedPassword, testpeer.SCRAMOptions{}); err != nil {
			peer.Errorf("AuthenticateSCRAM: %v", err)
			return
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "password="+mappedPassword)
	if err != nil {
		t.Fatalf("Connect with a SASLprep-mapped password: %v", err)
	}
	_ = physical.Close()
}

func TestConnectSCRAMWrongPassword(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if _, err := peer.AuthenticateSCRAM(testPassword, testpeer.SCRAMOptions{}); err != nil {
			if testpeer.IsInvalidProof(err) {
				_ = peer.ErrorResponse(
					wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
					wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateAuth},
					wire.ErrorField{Code: wire.ErrorMessage, Value: testAuthFailed},
				)
				return
			}
			peer.Errorf("AuthenticateSCRAM: %v", err)
		}
	})

	_, err := connectPeer(t, srv, "password=wrong")
	if err == nil || !strings.Contains(err.Error(), testSQLStateAuth) {
		t.Fatalf("error = %v, want SQLSTATE 28P01", err)
	}
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != testSQLStateAuth {
		t.Fatalf("error %v is not a 28P01 *kingbase.Error", err)
	}
}

func TestConnectSCRAMRejectsBadServerSignature(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if _, err := peer.AuthenticateSCRAM(testPassword, testpeer.SCRAMOptions{CorruptServerSignature: true}); err != nil {
			peer.Errorf("AuthenticateSCRAM: %v", err)
			return
		}
		// The client must abort; ignore the write failure.
		_ = peer.StartupOK(nil)
	})

	_, err := connectPeer(t, srv, "password="+testPassword)
	if err == nil || !strings.Contains(err.Error(), "server signature mismatch") {
		t.Fatalf("error = %v, want SCRAM server signature mismatch", err)
	}
}

func TestConnectSCRAMRejectsUnsupportedMechanism(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationSASL("SCRAM-SHA-256-PLUS"))
	})

	_, err := connectPeer(t, srv, "password="+testPassword)
	if err == nil || !strings.Contains(err.Error(), "SCRAM-SHA-256") {
		t.Fatalf("error = %v, want unsupported mechanism error", err)
	}
}

// TestConnectSCRAMBoundsOfferedMechanismDiagnostic proves an untrusted
// mechanism name is not echoed unbounded or with raw control bytes.
func TestConnectSCRAMBoundsOfferedMechanismDiagnostic(t *testing.T) {
	physical := &conn{}
	offered := "bad\n" + strings.Repeat("x", 4096)
	err := physical.authenticateSCRAM([]string{offered})
	if err == nil {
		t.Fatal("authenticateSCRAM accepted an unsupported mechanism")
	}
	if strings.ContainsAny(err.Error(), "\n\r") {
		t.Error("the mechanism error contains raw line control characters")
	}
	if len(err.Error()) > 1024 {
		t.Errorf("the mechanism error is %d bytes, want a bounded diagnostic", len(err.Error()))
	}
}

func TestConnectSM3(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if err := peer.AuthenticateSM3(testUser, testPassword); err != nil {
			peer.Errorf("AuthenticateSM3: %v", err)
			return
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "password="+testPassword)
	if err != nil {
		t.Fatalf("Connect with SM3: %v", err)
	}
	_ = physical.Close()
}

func TestConnectSM3WrongPassword(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if err := peer.AuthenticateSM3(testUser, testPassword); err != nil {
			_ = peer.ErrorResponse(
				wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
				wire.ErrorField{Code: wire.ErrorCode, Value: testSQLStateAuth},
				wire.ErrorField{Code: wire.ErrorMessage, Value: testAuthFailed},
			)
			return
		}
	})

	_, err := connectPeer(t, srv, "password=wrong")
	if err == nil || !strings.Contains(err.Error(), testSQLStateAuth) {
		t.Fatalf("error = %v, want SQLSTATE 28P01", err)
	}
}

func TestConnectRequiresConfiguredPassword(t *testing.T) {
	challenges := []struct {
		name    string
		payload []byte
	}{
		{name: "cleartext", payload: wire.EncodeAuthenticationCleartext()},
		{name: "md5", payload: wire.EncodeAuthenticationMD5([4]byte{1, 2, 3, 4})},
		{name: "sasl", payload: wire.EncodeAuthenticationSASL("SCRAM-SHA-256")},
		{name: "sm3", payload: wire.EncodeAuthenticationSM3([4]byte{1, 2, 3, 4})},
	}
	for _, challenge := range challenges {
		t.Run(challenge.name, func(t *testing.T) {
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				if _, err := peer.ReadStartup(); err != nil {
					return
				}
				_ = peer.WriteMessage(wire.MsgAuthentication, challenge.payload)
			})
			_, err := connectPeer(t, srv, "")
			if err == nil || !strings.Contains(err.Error(), "password") {
				t.Fatalf("error = %v, want missing-password error", err)
			}
		})
	}
}

func TestConnectWithKeepAlivesDisabled(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "keepalives=0 keepalives_idle=5")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = physical.Close()
}

func TestConnectFallbackApplicationName(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		params, err := peer.ReadStartup()
		if err != nil {
			peer.Errorf("read startup: %v", err)
			return
		}
		if name := startupParam(params, "application_name"); name != "fallback-svc" {
			peer.Errorf("application_name = %q, want fallback-svc", name)
			return
		}
		if err := peer.StartupOK(nil); err != nil {
			peer.Errorf("StartupOK: %v", err)
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "fallback_application_name=fallback-svc")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_ = physical.Close()
}

func TestWrongProtocolPeerDiagnosticsBounded(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = listener.Close() }()

	var accepts atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		peer, err := listener.Accept()
		if err != nil {
			return
		}
		accepts.Add(1)
		payload := "HTTP/1.1 400 Bad Request\r\n" + strings.Repeat("X", 4096) + "\r\n\r\n"
		_, _ = peer.Write([]byte(payload))
		_ = peer.Close()
	}()

	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	connector := &Connector{cfg: &Config{
		Network:        "tcp",
		Host:           host,
		Port:           port,
		User:           testUser,
		Database:       testDatabase,
		SSLMode:        SSLDisable,
		ConnectTimeout: 3 * time.Second,
	}}
	if _, err := connector.Connect(context.Background()); err == nil {
		t.Fatal("Connect succeeded against a non-PG peer")
	} else {
		message := err.Error()
		<-done
		if accepts.Load() != 1 {
			t.Errorf("peer accepted %d connections, want exactly 1 (no protocol fallback)", accepts.Load())
		}
		if len(message) > 512 {
			t.Errorf("diagnostic is %d bytes, want a bounded message", len(message))
		}
		if strings.Contains(message, "HTTP") || strings.Contains(message, strings.Repeat("X", 32)) {
			t.Errorf("diagnostic leaked peer payload: %q", message)
		}
		if !strings.Contains(message, "tcp handshake failed") {
			t.Errorf("diagnostic = %q, want the configured transport named", message)
		}
	}
}

func TestNonUTF8EncodingDiagnosticIsBounded(t *testing.T) {
	encoding := "LATIN" + strings.Repeat("A", 4096) + "\x1b"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			peer.Errorf("read startup: %v", err)
			return
		}
		if err := peer.StartupOK([][2]string{{startupEncoding, encoding}}); err != nil {
			peer.Errorf("StartupOK: %v", err)
		}
	})

	_, err := connectPeer(t, srv, "")
	if err == nil {
		t.Fatal("Connect accepted a non-UTF8 encoding")
	}
	message := err.Error()
	if !strings.Contains(message, startupEncoding) {
		t.Errorf("diagnostic = %q, want the rejected parameter named", message)
	}
	if len(message) > 512 {
		t.Errorf("diagnostic is %d bytes, want a bounded message", len(message))
	}
	if strings.ContainsRune(message, 0x1b) || strings.ContainsRune(message, 0x00) {
		t.Errorf("diagnostic contains raw control bytes: %q", message)
	}
	if !strings.Contains(message, "LATIN") {
		t.Errorf("diagnostic = %q, want a recognizable prefix of the value", message)
	}
}

// TestNewConnectorValidatesConfiguration proves the programmatic path applies the
// checks the DSN path performs, so it cannot reach the wire with a value the
// parser would have rejected.
func TestNewConnectorValidatesConfiguration(t *testing.T) {
	base := func() *Config {
		return &Config{
			Network:           networkTCP,
			Host:              testHost,
			Port:              defaultPort,
			User:              testUser,
			Database:          "tenant",
			ClientEncoding:    encodingUTF8,
			KeepAlives:        true,
			SSLMode:           SSLDisable,
			CompatibilityMode: ModeAuto,
			WireProtocol:      WirePG,
		}
	}
	injected := base()
	injected.Options = "x\x00" + "user=admin"
	if _, err := NewConnector(injected); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("NewConnector(Options with NUL) error = %v, want a NUL rejection", err)
	}
	outOfRange := base()
	outOfRange.Port = 70000
	if _, err := NewConnector(outOfRange); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("NewConnector(port 70000) error = %v, want a range rejection", err)
	}
	material := base()
	material.SSLRootCert = "/tmp/ca.pem"
	if _, err := NewConnector(material); err == nil || !strings.Contains(err.Error(), "TLS material") {
		t.Errorf("NewConnector(TLS material with disable) error = %v, want a TLS rejection", err)
	}
	normalized := base()
	normalized.Network = ""
	normalized.Database = ""
	connector, err := NewConnector(normalized)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	snapshot := connector.snapshot()
	if snapshot.Network != networkTCP {
		t.Errorf("network = %q, want tcp", snapshot.Network)
	}
	if snapshot.Database != testUser {
		t.Errorf("database = %q, want the user name", snapshot.Database)
	}
}

// TestSessionParametersAreBounded keeps a server from growing the session map one
// frame at a time.
func TestSessionParametersAreBounded(t *testing.T) {
	c := &conn{params: make(map[string]string, maxSessionParameters)}
	for i := 0; i < maxSessionParameters; i++ {
		if err := c.setParameter("p"+strconv.Itoa(i), "v"); err != nil {
			t.Fatalf("setParameter(%d): %v", i, err)
		}
	}
	if err := c.setParameter("overflow", "v"); err == nil {
		t.Fatal("setParameter accepted a parameter past the cap")
	}
	if err := c.setParameter("p0", "w"); err != nil {
		t.Errorf("setParameter replacing an existing value: %v", err)
	}
	if err := c.setParameter("big", strings.Repeat("x", maxSessionParameterBytes+1)); err == nil {
		t.Error("setParameter accepted a value past the size cap")
	}
	if err := c.setParameter(strings.Repeat("n", maxSessionParameterNameBytes+1), "v"); err == nil {
		t.Error("setParameter accepted a name past the size cap")
	}
}

// TestReadSASLDataSkipsNotices proves a run of notices between authentication
// exchanges is consumed iteratively and the real message is still examined.
func TestReadSASLDataSkipsNotices(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()
	physical := &conn{
		cfg:     &Config{},
		netConn: client,
		reader:  wire.NewReader(client, 0),
		writer:  wire.NewWriter(client),
		params:  make(map[string]string),
	}
	go func() {
		writer := wire.NewWriter(server)
		for i := 0; i < 16; i++ {
			notice := wire.EncodeNoticeResponse(wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"})
			if err := writer.WriteMessage(wire.MsgNoticeResponse, notice); err != nil {
				return
			}
		}
		_ = writer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationSASLFinal([]byte("v=xyz")))
	}()
	_, err := physical.readSASLData(wire.AuthSASLContinue)
	if err == nil {
		t.Fatal("readSASLData accepted a mismatched authentication code")
	}
	if !strings.Contains(err.Error(), "unexpected authentication request") {
		t.Errorf("readSASLData error = %v, want the code mismatch after the notices", err)
	}
}

// TestHandshakeErrorPaths covers the startup-frame failures the handshake
// reports instead of publishing a half-initialized session.
func TestHandshakeErrorPaths(t *testing.T) {
	cases := []struct {
		name   string
		script func(*testpeer.Conn)
		want   string
	}{
		{
			name: "malformed parameter status",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgParameterStatus, []byte{'a'})
			},
			want: "malformed ParameterStatus",
		},
		{
			name: "oversized parameter name",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgParameterStatus,
					wire.EncodeParameterStatus(strings.Repeat("n", maxSessionParameterNameBytes+1), "v"))
			},
			want: "session parameter name",
		},
		{
			name: "malformed backend key data",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgBackendKeyData, []byte{1})
			},
			want: "malformed BackendKeyData",
		},
		{
			name: "malformed ready for query",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationOk())
				_ = peer.WriteMessage(wire.MsgReadyForQuery, nil)
			},
			want: "malformed ReadyForQuery",
		},
		{
			name: "unsupported protocol level",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgNegotiateProtocolLevel, nil)
			},
			want: "does not support protocol",
		},
		{
			name: "unexpected startup message",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgCommandComplete, wire.EncodeCommandComplete("SELECT 1"))
			},
			want: "unexpected message",
		},
		{
			name: "malformed authentication request",
			script: func(peer *testpeer.Conn) {
				_ = peer.WriteMessage(wire.MsgAuthentication, []byte{1})
			},
			want: "malformed authentication request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				if _, err := peer.ReadStartup(); err != nil {
					return
				}
				tc.script(peer)
			})
			_, err := connectPeer(t, srv, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Connect error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestHandleAuthenticationRejectsMalformedAndUnexpected(t *testing.T) {
	physical := &conn{cfg: &Config{User: "alice", Password: "secret"}}
	if err := physical.handleAuthentication([]byte{1}); err == nil ||
		!strings.Contains(err.Error(), "malformed authentication request") {
		t.Errorf("handleAuthentication(short) = %v, want a malformed-request error", err)
	}
	if err := physical.handleAuthentication(wire.EncodeAuthenticationSASLContinue(nil)); err == nil ||
		!strings.Contains(err.Error(), "unexpected authentication request") {
		t.Errorf("handleAuthentication(SASLContinue) = %v, want an unexpected-request error", err)
	}
}

func TestHandshakeWriteFailure(t *testing.T) {
	client, server := net.Pipe()
	_ = server.Close()
	physical := &conn{
		cfg:     &Config{User: "alice"},
		netConn: client,
		writer:  wire.NewWriter(client),
		params:  make(map[string]string),
	}
	if err := physical.handshake(); err == nil || !strings.Contains(err.Error(), "send startup packet") {
		t.Fatalf("handshake on a closed socket = %v, want a send-startup error", err)
	}
}

func TestWritePasswordFailure(t *testing.T) {
	client, server := net.Pipe()
	_ = server.Close()
	physical := &conn{writer: wire.NewWriter(client)}
	if err := physical.writePassword("secret"); err == nil || !strings.Contains(err.Error(), "send password") {
		t.Fatalf("writePassword on a closed socket = %v, want a send-password error", err)
	}
}

func TestAuthenticateSCRAMWriteFailure(t *testing.T) {
	client, server := net.Pipe()
	_ = server.Close()
	physical := &conn{
		cfg:     &Config{User: "alice", Password: "secret"},
		netConn: client,
		writer:  wire.NewWriter(client),
		params:  make(map[string]string),
	}
	if err := physical.authenticateSCRAM([]string{auth.SCRAMMechanism}); err == nil ||
		!strings.Contains(err.Error(), "send SASL initial response") {
		t.Fatalf("authenticateSCRAM on a closed socket = %v, want a send error", err)
	}
}

func TestAuthenticateSCRAMReadFailure(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if err := peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationSASL(auth.SCRAMMechanism)); err != nil {
			return
		}
		if _, _, err := peer.ReadMessage(); err != nil {
			return
		}
		_ = peer.Close()
	})
	_, err := connectPeer(t, srv, "password="+testPassword)
	if err == nil || !strings.Contains(err.Error(), "read SASL response") {
		t.Fatalf("Connect error = %v, want a SASL read error", err)
	}
}

func TestAuthenticateSCRAMRejectsMalformedServerFirst(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if _, err := peer.ReadStartup(); err != nil {
			return
		}
		if err := peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationSASL(auth.SCRAMMechanism)); err != nil {
			return
		}
		if _, _, err := peer.ReadMessage(); err != nil {
			return
		}
		_ = peer.WriteMessage(wire.MsgAuthentication, wire.EncodeAuthenticationSASLContinue([]byte("garbage")))
	})
	_, err := connectPeer(t, srv, "password="+testPassword)
	if err == nil || !strings.Contains(err.Error(), "SCRAM") {
		t.Fatalf("Connect error = %v, want a SCRAM server-first error", err)
	}
}

// TestAuthenticateSCRAMResponseWriteFailure proves a socket that dies after the
// server-first message surfaces as a send error, not as an accepted session.
func TestAuthenticateSCRAMResponseWriteFailure(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	physical := &conn{
		cfg:     &Config{User: "alice", Password: "secret"},
		netConn: client,
		reader:  wire.NewReader(client, 0),
		writer:  wire.NewWriter(client),
		params:  make(map[string]string),
	}
	go func() {
		defer func() { _ = server.Close() }()
		reader := wire.NewReader(server, 0)
		typ, payload, err := reader.ReadMessage()
		if err != nil || typ != wire.MsgPassword {
			return
		}
		_, initial, err := wire.DecodeSASLInitialResponse(payload)
		if err != nil {
			return
		}
		index := strings.LastIndex(string(initial), ",r=")
		if index < 0 {
			return
		}
		serverFirst := "r=" + string(initial[index+3:]) + "srv,s=c2FsdA==,i=4096"
		_ = wire.NewWriter(server).WriteMessage(wire.MsgAuthentication,
			wire.EncodeAuthenticationSASLContinue([]byte(serverFirst)))
	}()
	if err := physical.authenticateSCRAM([]string{auth.SCRAMMechanism}); err == nil ||
		!strings.Contains(err.Error(), "send SASL response") {
		t.Fatalf("authenticateSCRAM = %v, want a send-response error", err)
	}
}

func TestReadSASLDataErrorBranches(t *testing.T) {
	cases := []struct {
		name        string
		typ         wire.MsgType
		payload     []byte
		closeServer bool
		want        string
	}{
		{name: "malformed authentication", typ: wire.MsgAuthentication, payload: []byte{1}, want: "malformed authentication request"},
		{name: "unexpected message", typ: wire.MsgCommandComplete, payload: wire.EncodeCommandComplete("SELECT 1"), want: "unexpected message"},
		{name: "read failure", closeServer: true, want: "read SASL response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			physical := &conn{
				cfg:     &Config{},
				netConn: client,
				reader:  wire.NewReader(client, 0),
				writer:  wire.NewWriter(client),
				params:  make(map[string]string),
			}
			go func() {
				if tc.closeServer {
					_ = server.Close()
					return
				}
				_ = wire.NewWriter(server).WriteMessage(tc.typ, tc.payload)
				_ = server.Close()
			}()
			_, err := physical.readSASLData(wire.AuthSASLContinue)
			_ = client.Close()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("readSASLData = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestSetParameterInvalidatesSessionZone(t *testing.T) {
	physical := &conn{params: make(map[string]string)}
	if err := physical.setParameter(sessionTimeZoneParameter, "UTC"); err != nil {
		t.Fatalf("setParameter: %v", err)
	}
	if zone := physical.sessionLocation(); zone == nil || zone.String() != "UTC" {
		t.Fatalf("sessionLocation = %v, want UTC", zone)
	}
	if err := physical.setParameter(sessionTimeZoneParameter, "Europe/Berlin"); err != nil {
		t.Fatalf("setParameter: %v", err)
	}
	if zone := physical.sessionLocation(); zone == nil || zone.String() != "Europe/Berlin" {
		t.Fatalf("sessionLocation after change = %v, want Europe/Berlin", zone)
	}
}

func TestSessionLocationUnloadableZone(t *testing.T) {
	physical := &conn{params: map[string]string{sessionTimeZoneParameter: "Nowhere/Atlantis"}}
	if zone := physical.sessionLocation(); zone != nil {
		t.Fatalf("sessionLocation = %v, want nil for an unloadable zone", zone)
	}
	// The second call must report the cached failure without reloading.
	if zone := physical.sessionLocation(); zone != nil {
		t.Fatalf("cached sessionLocation = %v, want nil", zone)
	}
	alias := &conn{params: map[string]string{"TIME_ZONE": "UTC"}}
	if zone := alias.sessionLocation(); zone == nil || zone.String() != "UTC" {
		t.Fatalf("sessionLocation via TIME_ZONE = %v, want UTC", zone)
	}
	if zone := (&conn{params: map[string]string{}}).sessionLocation(); zone != nil {
		t.Fatalf("sessionLocation without a report = %v, want nil", zone)
	}
}

func TestSetParameterRejectsOversizedValue(t *testing.T) {
	physical := &conn{params: make(map[string]string)}
	err := physical.setParameter("setting", strings.Repeat("x", maxSessionParameterBytes+1))
	if err == nil || !strings.Contains(err.Error(), `session parameter "setting"`) {
		t.Fatalf("setParameter(oversized value) = %v, want a bounded-value error", err)
	}
}

// sessionCovCloseErrorConn makes Close fail while the embedded pipe still
// supports the deadline and write the driver performs before closing.
type sessionCovCloseErrorConn struct {
	net.Conn
}

func (c sessionCovCloseErrorConn) Close() error {
	_ = c.Conn.Close()
	return errors.New("close failed")
}

func TestConnCloseReportsError(t *testing.T) {
	client, server := net.Pipe()
	go func() {
		reader := wire.NewReader(server, 0)
		_, _, _ = reader.ReadMessage()
		_ = server.Close()
	}()
	physical := &conn{
		netConn: sessionCovCloseErrorConn{client},
		writer:  wire.NewWriter(client),
	}
	if err := physical.Close(); err == nil || !strings.Contains(err.Error(), "close:") {
		t.Fatalf("Close = %v, want a wrapped close error", err)
	}
	if physical.netConn != nil {
		t.Fatal("Close left the connection published")
	}
}
