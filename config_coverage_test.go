package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// sessionCovDeadlineContext reports a past deadline while Err stays nil, which
// is the window connectFailure classifies as budget expiry before the context
// timer has observed it.
type sessionCovDeadlineContext struct {
	deadline time.Time
}

func (c sessionCovDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (sessionCovDeadlineContext) Done() <-chan struct{}         { return nil }
func (sessionCovDeadlineContext) Err() error                    { return nil }
func (sessionCovDeadlineContext) Value(any) any                 { return nil }

// sessionCovTimeoutError is a net.Error whose Timeout reports true.
type sessionCovTimeoutError struct{}

func (sessionCovTimeoutError) Error() string   { return "i/o timeout" }
func (sessionCovTimeoutError) Timeout() bool   { return true }
func (sessionCovTimeoutError) Temporary() bool { return false }

// sessionCovDSN builds a libpq DSN for a scripted peer.
func sessionCovDSN(t *testing.T, srv *testpeer.Server, extra string) string {
	t.Helper()
	host, port, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("split peer address: %v", err)
	}
	return "host=" + host + " port=" + port + " user=alice dbname=tenant sslmode=disable " + extra
}

func TestConfigEnumStrings(t *testing.T) {
	for _, tc := range []struct {
		mode CompatibilityMode
		want string
	}{
		{ModeAuto, "auto"},
		{ModePG, "pg"},
		{ModeOracle, "oracle"},
		{ModeMySQL, modeMySQLName},
		{ModeSQLServer, "sqlserver"},
		{CompatibilityMode(99), unknownName},
	} {
		if got := tc.mode.String(); got != tc.want {
			t.Errorf("CompatibilityMode(%d).String() = %q, want %q", int(tc.mode), got, tc.want)
		}
	}
	for _, tc := range []struct {
		protocol WireProtocol
		want     string
	}{
		{WirePG, "pg"},
		{WireMySQL, modeMySQLName},
		{WireProtocol(9), "unknown(9)"},
	} {
		if got := tc.protocol.String(); got != tc.want {
			t.Errorf("WireProtocol(%d).String() = %q, want %q", int(tc.protocol), got, tc.want)
		}
	}
	for _, tc := range []struct {
		mode SSLMode
		want string
	}{
		{SSLModeUnspecified, "unspecified"},
		{SSLDisable, "disable"},
		{SSLRequire, "require"},
		{SSLVerifyCA, "verify-ca"},
		{SSLVerifyFull, "verify-full"},
		{SSLMode(99), unknownName},
	} {
		if got := tc.mode.String(); got != tc.want {
			t.Errorf("SSLMode(%d).String() = %q, want %q", int(tc.mode), got, tc.want)
		}
	}
	for _, tc := range []struct {
		attrs TargetSessionAttrs
		want  string
	}{
		{TargetSessionAny, "any"},
		{TargetSessionReadWrite, "read-write"},
		{TargetSessionReadOnly, "read-only"},
		{TargetSessionAttrs(99), "any"},
	} {
		if got := tc.attrs.String(); got != tc.want {
			t.Errorf("TargetSessionAttrs(%d).String() = %q, want %q", int(tc.attrs), got, tc.want)
		}
	}
}

func TestParseConfigEnumInputs(t *testing.T) {
	if cfg := mustParse(t, "compatibilityMode=auto"); cfg.CompatibilityMode != ModeAuto {
		t.Errorf("compatibilityMode=auto = %v, want auto", cfg.CompatibilityMode)
	}
	if cfg := mustParse(t, "target_session_attrs=any"); cfg.TargetSessionAttrs != TargetSessionAny {
		t.Errorf("target_session_attrs=any = %v, want any", cfg.TargetSessionAttrs)
	}
	if cfg := mustParse(t, "target_session_attrs=readwrite"); cfg.TargetSessionAttrs != TargetSessionReadWrite {
		t.Errorf("target_session_attrs=readwrite = %v, want read-write", cfg.TargetSessionAttrs)
	}
	if cfg := mustParse(t, "target_session_attrs=readonly"); cfg.TargetSessionAttrs != TargetSessionReadOnly {
		t.Errorf("target_session_attrs=readonly = %v, want read-only", cfg.TargetSessionAttrs)
	}
	if _, err := ParseConfig("compatibilityMode=bogus"); err == nil ||
		!strings.Contains(err.Error(), "unknown compatibilityMode") {
		t.Fatalf("ParseConfig(bad compatibilityMode) = %v, want an unknown-mode error", err)
	}
}

func TestConfigCloneNil(t *testing.T) {
	var cfg *Config
	if got := cfg.clone(); got != nil {
		t.Fatalf("(*Config)(nil).clone() = %+v, want nil", got)
	}
}

func TestSameParameterValue(t *testing.T) {
	for _, tc := range []struct {
		kind paramKind
		a, b string
		want bool
	}{
		{paramSSLMode, "require", "REQUIRE", true},
		{paramSSLMode, "require", "disable", false},
		{paramCompatibilityMode, "mysql", "MYSQL", true},
		{paramCompatibilityMode, "oracle", "pg", false},
		{paramWireProtocol, "pg", "PG", true},
		{paramWireProtocol, "pg", "mysql", false},
		{paramTargetSessionAttrs, "read-write", "readwrite", true},
		{paramTargetSessionAttrs, "read-write", "read-only", false},
		{paramHost, "db.example", "db.example", true},
		{paramHost, "db.example", "DB.EXAMPLE", false},
	} {
		if got := sameParameterValue(tc.kind, tc.a, tc.b); got != tc.want {
			t.Errorf("sameParameterValue(%d, %q, %q) = %v, want %v", tc.kind, tc.a, tc.b, got, tc.want)
		}
	}
}

func TestConfigApplyUnknownKindAndParamNames(t *testing.T) {
	cfg := &Config{}
	if err := cfg.apply(paramUnknown, "x"); err == nil ||
		!strings.Contains(err.Error(), "unknown configuration parameter") {
		t.Fatalf("apply(paramUnknown) = %v, want an unknown-parameter error", err)
	}
	for _, tc := range []struct {
		kind paramKind
		want string
	}{
		{paramBinaryParameters, "binary_parameters"},
		{paramDisablePreparedBinaryResult, "disable_prepared_binary_result"},
		{paramGetLastInsertID, "get_last_insert_id"},
		{paramKeepalives, "keepalives"},
		{paramKeepalivesIdle, "keepalives_idle"},
		{paramKeepalivesInterval, "keepalives_interval"},
		{paramKeepalivesCount, "keepalives_count"},
		{paramTargetSessionAttrs, "target_session_attrs"},
		{paramHost, unknownName},
	} {
		if got := paramName(tc.kind); got != tc.want {
			t.Errorf("paramName(%d) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestValidateEnumsDirect(t *testing.T) {
	empty := &Config{Port: defaultPort}
	if err := empty.validateEnums(); err != nil || empty.Network != networkTCP {
		t.Fatalf("validateEnums on an empty config = %v, network %q; want tcp", err, empty.Network)
	}
	for _, tc := range []struct {
		name string
		cfg  *Config
	}{
		{"sslmode", &Config{Port: defaultPort, SSLMode: SSLMode(99)}},
		{"compatibility mode", &Config{Port: defaultPort, CompatibilityMode: CompatibilityMode(99)}},
		{"wire protocol", &Config{Port: defaultPort, WireProtocol: WireProtocol(99)}},
		{"port", &Config{Port: 70000}},
		{"port list", &Config{Port: defaultPort, Ports: []int{0}}},
	} {
		if err := tc.cfg.validateEnums(); err == nil {
			t.Errorf("validateEnums accepted an out-of-range %s", tc.name)
		}
	}
}

func TestApplyDefaultsPortFromList(t *testing.T) {
	cfg := &Config{Hosts: []string{"db1"}, Ports: []int{1111}}
	cfg.applyDefaults()
	if cfg.Port != 1111 {
		t.Fatalf("applyDefaults Port = %d, want the first port 1111", cfg.Port)
	}
}

func TestMarkExplicitFields(t *testing.T) {
	cfg := &Config{
		Host:                        "h",
		Port:                        5432,
		User:                        "u",
		Password:                    "p",
		Database:                    "d",
		CompatibilityMode:           ModePG,
		SSLMode:                     SSLDisable,
		SSLCert:                     "cert",
		SSLKey:                      "key",
		SSLRootCert:                 "root",
		ApplicationName:             "app",
		FallbackApplicationName:     "fallback",
		Options:                     "options",
		SearchPath:                  "public",
		ConnectTimeout:              time.Second,
		TargetSessionAttrs:          TargetSessionReadWrite,
		ClientEncoding:              encodingUTF8,
		KeepAlivesSet:               true,
		KeepAlivesIdle:              time.Second,
		BinaryParameters:            true,
		DisablePreparedBinaryResult: true,
		GetLastInsertID:             true,
	}
	explicit := make(map[paramKind]bool)
	cfg.markExplicitFields(explicit)
	for _, kind := range []paramKind{
		paramHost, paramPort, paramUser, paramPassword, paramDatabase,
		paramCompatibilityMode, paramSSLMode, paramSSLCert, paramSSLKey, paramSSLRootCert,
		paramApplicationName, paramFallbackApplicationName, paramOptions, paramSearchPath,
		paramConnectTimeout, paramTargetSessionAttrs, paramClientEncoding,
		paramKeepalives, paramKeepalivesIdle,
		paramBinaryParameters, paramDisablePreparedBinaryResult, paramGetLastInsertID,
	} {
		if !explicit[kind] {
			t.Errorf("markExplicitFields did not mark paramKind %d", kind)
		}
	}
}

func TestPrepareEnvironmentError(t *testing.T) {
	t.Setenv("KINGBASE_KEEPALIVES_IDLE", "not-a-number")
	if _, err := NewConnector(&Config{Host: "h", Port: 5432, User: "u", SSLMode: SSLDisable}); err == nil ||
		!strings.Contains(err.Error(), "keepalives_idle") {
		t.Fatalf("NewConnector with an invalid environment value = %v, want a keepalives_idle error", err)
	}
}

func TestEnvironmentAliasSameValueAccepted(t *testing.T) {
	t.Setenv("KINGBASE_MODE", "pg")
	t.Setenv("KINGBASE_COMPATIBILITYMODE", "PG")
	cfg := mustParse(t, "user=alice")
	if cfg.CompatibilityMode != ModePG {
		t.Fatalf("CompatibilityMode = %v, want pg from the agreeing aliases", cfg.CompatibilityMode)
	}
}

func TestSplitURLAuthorityWithoutScheme(t *testing.T) {
	if authority, hostPart, ok := splitURLAuthority("host=localhost"); ok || authority != "" || hostPart != "" {
		t.Fatalf("splitURLAuthority(key=value) = %q, %q, %v; want no authority", authority, hostPart, ok)
	}
	if _, _, ok := splitURLAuthority("kingbase://u@h/db"); !ok {
		t.Fatal("splitURLAuthority rejected a URL DSN")
	}
}

func TestParseURLAuthorityEmpty(t *testing.T) {
	hosts, ports, err := parseURLAuthority("")
	if err != nil || hosts != nil || ports != nil {
		t.Fatalf("parseURLAuthority(\"\") = %v, %v, %v; want all nil", hosts, ports, err)
	}
}

func TestSplitHostPortDirect(t *testing.T) {
	for _, tc := range []struct {
		part     string
		wantHost string
		wantPort int
		wantErr  bool
	}{
		{"[::1", "", 0, true},
		{"[::1]", "::1", 0, false},
		{"[::1]x", "", 0, true},
		{"", "", 0, true},
		{"::1", "", 0, true},
		{"h:x", "", 0, true},
		{"h:5432", "h", 5432, false},
		{"h", "h", 0, false},
	} {
		host, port, err := splitHostPort(tc.part)
		if tc.wantErr {
			if err == nil {
				t.Errorf("splitHostPort(%q) = %q, %d, nil; want an error", tc.part, host, port)
			}
			continue
		}
		if err != nil || host != tc.wantHost || port != tc.wantPort {
			t.Errorf("splitHostPort(%q) = %q, %d, %v; want %q, %d", tc.part, host, port, err, tc.wantHost, tc.wantPort)
		}
	}
}

func TestParseQueryEdgeCases(t *testing.T) {
	if cfg := mustParse(t, "kingbase://u@h/db?sslmode=disable&&application_name=x"); cfg.ApplicationName != "x" {
		t.Errorf("ApplicationName = %q, want x with an empty query pair skipped", cfg.ApplicationName)
	}
	for _, dsn := range []string{
		"kingbase://u@h/db?%zz=1",
		"kingbase://u@h/db?x=%zz",
	} {
		if _, err := ParseConfig(dsn); err == nil || !strings.Contains(err.Error(), "DSN query parameter") {
			t.Errorf("ParseConfig(%q) = %v, want a query-escape error", dsn, err)
		}
	}
}

func TestParseURLListDSNVariants(t *testing.T) {
	withoutPorts := mustParse(t, "kingbase://alice@h1,h2/db?sslmode=disable")
	if got := withoutPorts.endpoints(); len(got) != 2 || got[0].address != "h1:54321" || got[1].address != "h2:54321" {
		t.Errorf("endpoints = %+v, want both hosts on the default port", got)
	}
	withPassword := mustParse(t, "kingbase://u:p@h1:1,h2:2/db?sslmode=disable")
	if withPassword.Password != "p" {
		t.Errorf("Password = %q, want p from the list authority", withPassword.Password)
	}
	for _, tc := range []struct {
		dsn  string
		want string
	}{
		{"mysql://u@h1:1,h2:2/db", "unsupported DSN scheme"},
		{"kingbase://u%zz:p@h1:1,h2:2/db", "invalid DSN URL"},
		{"kingbase://u@h1:1,h2:2/db?%zz=1", "DSN query parameter"},
	} {
		if _, err := ParseConfig(tc.dsn); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ParseConfig(%q) = %v, want %q", tc.dsn, err, tc.want)
		}
	}
}

func TestParseKeyValueSpaceInKey(t *testing.T) {
	if _, err := ParseConfig("us er=x"); err == nil ||
		!strings.Contains(err.Error(), "invalid DSN parameter name") {
		t.Fatalf("ParseConfig(space in key) = %v, want an invalid-name error", err)
	}
}

func TestConfigEndpointUnix(t *testing.T) {
	cfg := &Config{Network: networkUnix}
	got := cfg.endpoint("/var/run/kingbase", 5432)
	if got.network != networkUnix || got.address != "/var/run/kingbase/.s.PGSQL.5432" {
		t.Fatalf("unix endpoint = %+v, want the socket path", got)
	}
}

func TestUncertainAndServerErrorHelpers(t *testing.T) {
	if err := uncertain(nil); err != nil {
		t.Fatalf("uncertain(nil) = %v, want nil", err)
	}
	wrapped := &UncertainError{Err: errors.New("boom")}
	if got := uncertain(wrapped); got != wrapped {
		t.Fatalf("uncertain(already uncertain) = %v, want the same error", got)
	}
	if err := serverError([]byte{}); err == nil ||
		!strings.Contains(err.Error(), "malformed error response") {
		t.Fatalf("serverError(empty) = %v, want a malformed-response error", err)
	}
	if _, ok := atoiField("x"); ok {
		t.Fatal("atoiField accepted a non-numeric value")
	}
	parsed := newServerError([]wire.ErrorField{
		{Code: wire.ErrorPosition, Value: "x"},
		{Code: wire.ErrorInternalPosition, Value: "y"},
	})
	if parsed.Extra[wire.ErrorPosition] != "x" || parsed.Extra[wire.ErrorInternalPosition] != "y" {
		t.Fatalf("unparseable positions = %v, want them preserved in Extra", parsed.Extra)
	}
}

func TestDriverOpenAndConnectorErrors(t *testing.T) {
	driver := &Driver{}
	if _, err := driver.Open("bogus"); err == nil {
		t.Fatal("Driver.Open accepted an invalid DSN")
	}
	if _, err := driver.OpenConnector("bogus"); err == nil {
		t.Fatal("Driver.OpenConnector accepted an invalid DSN")
	}
	connector := &Connector{}
	if connector.Config() != nil {
		t.Fatal("empty Connector.Config() returned a configuration")
	}
	if _, err := connector.Connect(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "no configuration") {
		t.Fatalf("empty Connector.Connect() = %v, want a no-configuration error", err)
	}
	if connector.Driver() == nil {
		t.Fatal("Connector.Driver() returned nil")
	}
}

func TestDriverOpenConnects(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := (&Driver{}).Open(sessionCovDSN(t, srv, ""))
	if err != nil {
		t.Fatalf("Driver.Open: %v", err)
	}
	if err := physical.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestCursorRejectsEmptyAndNULName(t *testing.T) {
	tx := &sql.Tx{}
	if _, err := NewCursor(tx, ""); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("NewCursor(empty) = %v, want an empty-name error", err)
	}
	if _, err := NewCursor(tx, "c\x00d"); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("NewCursor(NUL) = %v, want a NUL error", err)
	}
	if cursor, err := NewCursor(tx, "c"); err != nil || cursor.Name() != "c" {
		t.Fatalf("NewCursor(valid) = %v, %v", cursor, err)
	}
}

func TestConnectorRejectsNonConnPhysical(t *testing.T) {
	var connector Connector
	if err := connector.pinResolvedMode(sessionCovFakeConn{}); err == nil ||
		!strings.Contains(err.Error(), "connector returned") {
		t.Fatalf("pinResolvedMode(fake) = %v, want a type error", err)
	}
}

// sessionCovFakeConn is a driver.Conn that is not a *conn.
type sessionCovFakeConn struct{}

func (sessionCovFakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (sessionCovFakeConn) Close() error                        { return nil }
func (sessionCovFakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func TestConnectFailureClassification(t *testing.T) {
	past := sessionCovDeadlineContext{deadline: time.Now().Add(-time.Second)}
	err := connectFailure(past, fmt.Errorf("wrapped: %w", sessionCovTimeoutError{}))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connectFailure past deadline = %v, want context.DeadlineExceeded", err)
	}
	plain := errors.New("dial refused")
	if got := connectFailure(context.Background(), plain); got != plain {
		t.Fatalf("connectFailure(plain) = %v, want the original error", got)
	}
}
