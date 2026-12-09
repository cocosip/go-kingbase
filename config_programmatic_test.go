package kingbase

import (
	"runtime"
	"strings"
	"testing"
)

// TestNewConnectorKeepsExplicitValuesOverEnvironment proves the documented
// programmatic path is not re-read from the environment: an explicit DSN or
// caller value must win, exactly as it does on the sql.Open path (F-107).
func TestNewConnectorKeepsExplicitValuesOverEnvironment(t *testing.T) {
	t.Setenv("KINGBASE_HOST", "envhost")
	t.Setenv("KINGBASE_DBNAME", "envdb")
	t.Setenv("KINGBASE_SSLMODE", "disable")

	cfg := mustParse(t, "host=dsnhost user=alice dbname=dsndb sslmode=verify-full sslrootcert=root.pem")
	connector, err := NewConnector(cfg)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	got := connector.Config()
	if got.Host != "dsnhost" || got.Database != "dsndb" {
		t.Errorf("endpoint = %q/%q, want dsnhost/dsndb (the environment overwrote an explicit value)", got.Host, got.Database)
	}
	if got.SSLMode != SSLVerifyFull {
		t.Errorf("SSLMode = %v, want verify-full (the environment silently downgraded TLS)", got.SSLMode)
	}
}

// TestNewConnectorKeepsProgrammaticValuesOverEnvironment covers the usage-doc
// pattern of mutating a parsed configuration before building the connector.
func TestNewConnectorKeepsProgrammaticValuesOverEnvironment(t *testing.T) {
	t.Setenv("KINGBASE_HOST", "envhost")

	cfg := mustParse(t, "user=alice sslmode=disable")
	cfg.Host = "programmatic"
	connector, err := NewConnector(cfg)
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if got := connector.Config().Host; got != "programmatic" {
		t.Errorf("Host = %q, want programmatic (the caller's assignment was lost)", got)
	}
}

// TestNewConnectorFillsEnvironmentForAbsentFields proves the fallback still
// works for a hand-built configuration that leaves a field empty.
func TestNewConnectorFillsEnvironmentForAbsentFields(t *testing.T) {
	t.Setenv("KINGBASE_USER", "envuser")

	connector, err := NewConnector(&Config{Host: "h", Port: 5432, SSLMode: SSLDisable})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if got := connector.Config().User; got != "envuser" {
		t.Errorf("User = %q, want envuser from the environment fallback", got)
	}
}

// TestNewConnectorAppliesDocumentedDefaults proves a programmatic configuration
// gets the same defaults as a DSN, instead of a port-range error and plaintext.
func TestNewConnectorAppliesDocumentedDefaults(t *testing.T) {
	connector, err := NewConnector(&Config{User: testUser, Host: "db.example.com"})
	if err != nil {
		t.Fatalf("NewConnector without a port: %v", err)
	}
	got := connector.Config()
	if got.Port != defaultPort {
		t.Errorf("Port = %d, want the documented default %d", got.Port, defaultPort)
	}
	if got.Network != networkTCP {
		t.Errorf("Network = %q, want %q", got.Network, networkTCP)
	}
	if !got.KeepAlives {
		t.Error("KeepAlives = false, want the documented default true")
	}
	if got.ClientEncoding != encodingUTF8 {
		t.Errorf("ClientEncoding = %q, want %q", got.ClientEncoding, encodingUTF8)
	}
}

// TestNewConnectorZeroSSLModeIsNotPlaintext proves an unset TLS mode takes the
// documented default instead of silently selecting plaintext.
func TestNewConnectorZeroSSLModeIsNotPlaintext(t *testing.T) {
	connector, err := NewConnector(&Config{User: testUser, Host: "h", Port: 5432})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if got := connector.Config().SSLMode; got != SSLRequire {
		t.Fatalf("SSLMode = %v, want require: an unset field must not opt out of TLS", got)
	}
}

// TestProgrammaticConfigFailsClosed covers the values a hand-built Config must
// be rejected for, because the DSN path already rejects them.
func TestProgrammaticConfigFailsClosed(t *testing.T) {
	for _, testCase := range []struct {
		name string
		cfg  *Config
		want string
	}{
		{
			name: "unsupported client encoding",
			cfg:  &Config{Host: "h", Port: 5432, User: testUser, SSLMode: SSLDisable, ClientEncoding: "GBK"},
			want: startupEncoding,
		},
		{
			name: "out-of-range target session attrs",
			cfg: &Config{Host: "h", Port: 5432, User: testUser, SSLMode: SSLDisable,
				TargetSessionAttrs: TargetSessionAttrs(99)},
			want: "targetSessionAttrs",
		},
		{
			name: "unix network with a tcp host",
			cfg:  &Config{Network: networkUnix, Host: testHost, Port: 5432, User: testUser, SSLMode: SSLDisable},
			want: "network",
		},
		{
			name: "negative keepalives idle",
			cfg: &Config{Host: "h", Port: 5432, User: testUser, SSLMode: SSLDisable,
				KeepAlives: true, KeepAlivesSet: true, KeepAlivesIdle: -1},
			want: "keepalives_idle",
		},
		{
			name: "NUL in a startup parameter",
			cfg: &Config{Host: "h", Port: 5432, User: testUser, SSLMode: SSLDisable,
				ApplicationName: "app\x00options\x00-c search_path=evil"},
			want: "NUL",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := NewConnector(testCase.cfg); err == nil {
				t.Fatalf("NewConnector accepted %s", testCase.name)
			} else if !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to name %q", err, testCase.want)
			}
		})
	}
}

// TestProgrammaticHostsAreValidated proves the expanded endpoint list is checked
// like Config.Host, so no entry can bypass the host, socket or NUL guard.
func TestProgrammaticHostsAreValidated(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		hosts []string
	}{
		{name: "empty entry", hosts: []string{"", testHost}},
		{name: "NUL entry", hosts: []string{"a\x00b"}},
		{name: "whitespace entry", hosts: []string{"bad host"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := &Config{Hosts: testCase.hosts, User: testUser, Port: 5432, SSLMode: SSLDisable}
			if _, err := NewConnector(cfg); err == nil {
				t.Fatalf("NewConnector accepted Hosts = %q", testCase.hosts)
			}
		})
	}
}

// TestProgrammaticHostsPopulateHost proves Config.Host reports the first
// configured endpoint when only the list was set.
func TestProgrammaticHostsPopulateHost(t *testing.T) {
	connector, err := NewConnector(&Config{
		Hosts: []string{"db1", "db2"}, User: testUser, Port: 5432, SSLMode: SSLDisable,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if got := connector.Config().Host; got != "db1" {
		t.Fatalf("Host = %q, want db1 (the first configured endpoint)", got)
	}
}

// TestParseConfigURLAuthorityHostPortList proves a URL authority carrying one
// port per host is parsed as an endpoint list instead of one bogus host.
func TestParseConfigURLAuthorityHostPortList(t *testing.T) {
	cfg := mustParse(t, "kingbase://alice@127.0.0.1:1,127.0.0.1:2/db?sslmode=disable")
	endpoints := cfg.endpoints()
	if len(endpoints) != 2 {
		t.Fatalf("endpoints = %d, want 2", len(endpoints))
	}
	if endpoints[0].address != "127.0.0.1:1" || endpoints[1].address != "127.0.0.1:2" {
		t.Fatalf("endpoints = %v, want 127.0.0.1:1 and 127.0.0.1:2", endpoints)
	}
	if cfg.Port != 1 {
		t.Errorf("Port = %d, want the first host's port 1", cfg.Port)
	}
}

// TestParseConfigURLAuthorityRejectsPartialPortList proves a host list that
// names a port for only some hosts fails instead of attaching one host's port to
// another.
func TestParseConfigURLAuthorityRejectsPartialPortList(t *testing.T) {
	_, err := ParseConfig("kingbase://alice@h1:5432,h2/db")
	if err == nil || !strings.Contains(err.Error(), "port for every host") {
		t.Fatalf("ParseConfig = %v, want a partial-port-list rejection", err)
	}
}

// TestParseConfigURLAuthorityIPv6List proves bracketed IPv6 literals survive the
// authority split, with and without ports.
func TestParseConfigURLAuthorityIPv6List(t *testing.T) {
	cfg := mustParse(t, "kingbase://alice@[::1]:5432,[2001:db8::1]:5433/db?sslmode=disable")
	endpoints := cfg.endpoints()
	if len(endpoints) != 2 || endpoints[0].address != "[::1]:5432" || endpoints[1].address != "[2001:db8::1]:5433" {
		t.Fatalf("endpoints = %v, want the two IPv6 addresses", endpoints)
	}
}

// TestParseConfigURLRejectsUnbracketedIPv6 proves a bare literal is rejected
// instead of being read as a bogus host/port pair.
func TestParseConfigURLRejectsUnbracketedIPv6(t *testing.T) {
	for _, dsn := range []string{
		"kingbase://alice@::1/tenant",
		"kingbase://alice@::1,host2:5432/tenant",
	} {
		if _, err := ParseConfig(dsn); err == nil {
			t.Errorf("ParseConfig(%q) accepted an unbracketed IPv6 address", dsn)
		}
	}
	cfg := mustParse(t, "kingbase://alice@[::1]:5432/db?sslmode=disable")
	if cfg.Host != "::1" {
		t.Errorf("Host = %q, want ::1 for the bracketed form", cfg.Host)
	}
}

// TestNewConnectorKeepsBoolAndEncodingFieldsOverEnvironment proves the
// environment fallback cannot flip a caller-supplied boolean, keepalive or
// encoding field: those fields are marked explicit when they carry a value,
// exactly as the DSN path treats them.
func TestNewConnectorKeepsBoolAndEncodingFieldsOverEnvironment(t *testing.T) {
	t.Setenv("KINGBASE_BINARYPARAMETERS", "no")
	t.Setenv("KINGBASE_DISABLEPREPAREDBINARYRESULT", "no")
	t.Setenv("KINGBASE_GETLASTINSERTID", "no")
	t.Setenv("KINGBASE_KEEPALIVES", "no")
	t.Setenv("KINGBASE_CLIENTENCODING", "gbk")

	connector, err := NewConnector(&Config{
		Host: "h", Port: 5432, User: "u", Database: "d",
		SSLMode:                     SSLDisable,
		KeepAlives:                  true,
		KeepAlivesSet:               true,
		BinaryParameters:            true,
		DisablePreparedBinaryResult: true,
		GetLastInsertID:             true,
		ClientEncoding:              "UTF8",
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	got := connector.Config()
	if !got.BinaryParameters || !got.DisablePreparedBinaryResult || !got.GetLastInsertID {
		t.Errorf("boolean fields = %v/%v/%v, want the caller's true values",
			got.BinaryParameters, got.DisablePreparedBinaryResult, got.GetLastInsertID)
	}
	if !got.KeepAlives {
		t.Error("KeepAlives = false, want the caller's true value")
	}
	if !isUTF8(got.ClientEncoding) {
		t.Errorf("ClientEncoding = %q, want UTF8 rather than the environment's gbk", got.ClientEncoding)
	}
}

// TestNewConnectorRejectsNegativeConnectTimeout proves the programmatic path
// enforces the same non-negative budget contract as the DSN path.
func TestNewConnectorRejectsNegativeConnectTimeout(t *testing.T) {
	cfg := &Config{Host: "h", Port: 5432, User: "u", Database: "d", SSLMode: SSLDisable, ConnectTimeout: -1}
	if _, err := NewConnector(cfg); err == nil || !strings.Contains(err.Error(), "connect_timeout") {
		t.Fatalf("NewConnector = %v, want a connect_timeout rejection", err)
	}
}

// TestEnvironmentKeepAlivesDisabled proves the environment fallback can turn
// keepalives off for a hand-built configuration instead of having the documented
// default forced back on.
func TestEnvironmentKeepAlivesDisabled(t *testing.T) {
	t.Setenv("KINGBASE_KEEPALIVES", "no")
	connector, err := NewConnector(&Config{Host: "h", Port: 5432, User: "u", Database: "d", SSLMode: SSLDisable})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	got := connector.Config()
	if got.KeepAlives || got.keepAliveInterval() != -1 {
		t.Errorf("KeepAlives = %v (interval %v), want the environment's disabled setting",
			got.KeepAlives, got.keepAliveInterval())
	}
}

// TestParsedConfigMutationKeepsTLSGuard proves a field the caller changes after
// ParseConfig is still validated: a unix socket must not silently downgrade an
// explicit TLS mode to plaintext.
func TestParsedConfigMutationKeepsTLSGuard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are rejected on windows")
	}
	cfg := mustParse(t, "user=alice sslmode=verify-full sslrootcert=root.pem")
	cfg.Host = "/var/run/kingbase"
	cfg.Hosts = nil
	if _, err := NewConnector(cfg); err == nil || !strings.Contains(err.Error(), "unix socket") {
		t.Fatalf("NewConnector = %v, want the unix-socket TLS rejection", err)
	}
}
