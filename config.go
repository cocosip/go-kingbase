package kingbase

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// defaultPort is the conventional KingbaseES TCP port. It is a default for
// configuration only, never a detection or fallback rule.
const defaultPort = 54321

// CompatibilityMode declares the KingbaseES compatibility semantics the client
// must apply. It never changes the server mode; the server report is
// authoritative and a conflict fails at connect.
type CompatibilityMode int

const (
	modeMySQLName = "mysql"
	unknownName   = "unknown"

	networkTCP      = "tcp"
	networkUnix     = "unix"
	encodingUTF8    = "UTF8"
	startupUser     = "user"
	startupDatabase = "database"
	startupEncoding = "client_encoding"
)

// Supported compatibility modes. ModeAuto requires authoritative server
// evidence at connect; it is not a default-semantics guess.
const (
	ModeAuto CompatibilityMode = iota
	ModePG
	ModeOracle
	ModeMySQL
	ModeSQLServer
)

// String returns the normalized mode name.
func (m CompatibilityMode) String() string {
	switch m {
	case ModeAuto:
		return "auto"
	case ModePG:
		return "pg"
	case ModeOracle:
		return "oracle"
	case ModeMySQL:
		return modeMySQLName
	case ModeSQLServer:
		return "sqlserver"
	default:
		return unknownName
	}
}

func parseCompatibilityMode(value string) (CompatibilityMode, error) {
	switch strings.ToLower(value) {
	case "auto":
		return ModeAuto, nil
	case "pg":
		return ModePG, nil
	case "oracle":
		return ModeOracle, nil
	case modeMySQLName:
		return ModeMySQL, nil
	case "sqlserver":
		return ModeSQLServer, nil
	default:
		return ModeAuto, fmt.Errorf("kingbase: unknown compatibilityMode %q (want auto, pg, oracle, mysql or sqlserver)", value)
	}
}

// WireProtocol selects the transport. It is independent of the compatibility
// mode: a mode never selects a handshake.
type WireProtocol int

// Supported transports. MySQL is a conditional backend and is rejected until
// it is implemented.
const (
	WirePG WireProtocol = iota
	WireMySQL
)

// String returns the normalized transport name.
func (w WireProtocol) String() string {
	switch w {
	case WirePG:
		return "pg"
	case WireMySQL:
		return modeMySQLName
	default:
		return fmt.Sprintf("unknown(%d)", int(w))
	}
}

// SSLMode is the requested TLS trust policy for TCP connections.
type SSLMode int

// Supported TLS trust policies.
const (
	// SSLModeUnspecified is the zero value: TLS was not configured, so the
	// documented default (require) applies. Plaintext must be requested with
	// SSLDisable, which keeps a hand-built Config from silently opting out of
	// TLS just because the field was left alone.
	SSLModeUnspecified SSLMode = iota
	SSLDisable
	SSLRequire
	SSLVerifyCA
	SSLVerifyFull
)

// String returns the normalized sslmode name.
func (m SSLMode) String() string {
	switch m {
	case SSLModeUnspecified:
		return "unspecified"
	case SSLDisable:
		return "disable"
	case SSLRequire:
		return "require"
	case SSLVerifyCA:
		return "verify-ca"
	case SSLVerifyFull:
		return "verify-full"
	default:
		return unknownName
	}
}

func parseSSLMode(value string) (SSLMode, error) {
	switch strings.ToLower(value) {
	case "disable":
		return SSLDisable, nil
	case "require":
		return SSLRequire, nil
	case "verify-ca":
		return SSLVerifyCA, nil
	case "verify-full":
		return SSLVerifyFull, nil
	default:
		return SSLDisable, fmt.Errorf("kingbase: unknown sslmode %q (want disable, require, verify-ca or verify-full)", value)
	}
}

// Config is a parsed connection configuration. ParseConfig returns an
// immutable value: no later DSN, environment or server input mutates it.
type Config struct {
	// Network is "tcp" or "unix".
	Network string
	// Host and Port are the first configured endpoint. A hand-built Config may
	// leave Port at zero to request the default port.
	Host string
	Port int
	// Hosts and Ports hold the expanded opt-in endpoint list; both are empty
	// for a single endpoint. A shorter list repeats its last entry.
	Hosts []string
	Ports []int

	User string
	// Password is kept verbatim and must never appear in diagnostics.
	Password string
	Database string

	CompatibilityMode CompatibilityMode
	WireProtocol      WireProtocol

	SSLMode     SSLMode
	SSLCert     string
	SSLKey      string
	SSLRootCert string

	ConnectTimeout time.Duration
	// KeepAlives is the opt-in flag for a hand-built Config; ParseConfig sets
	// it. KeepAlivesSet distinguishes "explicitly off" from "not configured"
	// so an unset field cannot silently disable keepalives.
	KeepAlives              bool
	KeepAlivesSet           bool
	KeepAlivesIdle          time.Duration
	ApplicationName         string
	FallbackApplicationName string
	ClientEncoding          string

	// TargetSessionAttrs selects the session kind a host must offer. Any means
	// no target check is performed.
	TargetSessionAttrs TargetSessionAttrs

	// NoticeHandler receives server notices; nil discards them.
	NoticeHandler NoticeHandler

	BinaryParameters            bool
	DisablePreparedBinaryResult bool
	GetLastInsertID             bool

	Options    string
	SearchPath string

	// parsed records that ParseConfig already applied the documented defaults
	// and the environment fallback, so prepare() must not apply either again.
	parsed bool
}

// clone returns an independent copy, including the endpoint slices, so a
// Connector snapshot cannot be changed through a caller-held configuration.
func (c *Config) clone() *Config {
	if c == nil {
		return nil
	}
	clone := *c
	clone.Hosts = append([]string(nil), c.Hosts...)
	clone.Ports = append([]int(nil), c.Ports...)
	return &clone
}

// TargetSessionAttrs is the opt-in target-selection policy for a host list.
type TargetSessionAttrs int

// Supported target-selection policies.
const (
	TargetSessionAny TargetSessionAttrs = iota
	TargetSessionReadWrite
	TargetSessionReadOnly
)

// String returns the normalized policy name.
func (t TargetSessionAttrs) String() string {
	switch t {
	case TargetSessionReadWrite:
		return "read-write"
	case TargetSessionReadOnly:
		return "read-only"
	default:
		return "any"
	}
}

func parseTargetSessionAttrs(value string) (TargetSessionAttrs, error) {
	switch normalizeParamName(value) {
	case "any":
		return TargetSessionAny, nil
	case "read-write", "readwrite":
		return TargetSessionReadWrite, nil
	case "read-only", "readonly":
		return TargetSessionReadOnly, nil
	case "primary", "standby", "prefer-standby", "preferstandby":
		return TargetSessionAny, fmt.Errorf("kingbase: target_session_attrs %q is not supported yet (it needs live cluster evidence)", value)
	default:
		return TargetSessionAny, fmt.Errorf("kingbase: unknown target_session_attrs %q (want any, read-write or read-only)", value)
	}
}

// ParseConfig parses a DSN in URL or libpq key=value form. It applies the
// documented normalization, aliases, defaults and validation, and fails on
// unknown or explicitly unsupported parameters. It never contacts a server.
func ParseConfig(dsn string) (*Config, error) {
	cfg := &Config{
		Network:           networkTCP,
		Host:              "localhost",
		Port:              defaultPort,
		CompatibilityMode: ModeAuto,
		WireProtocol:      WirePG,
		SSLMode:           SSLRequire,
		ClientEncoding:    encodingUTF8,
		KeepAlives:        true,
	}

	var params []parameter
	var err error
	if isURLDSN(dsn) {
		params, err = parseURLDSN(dsn)
	} else {
		params, err = parseKeyValueDSN(dsn)
	}
	if err != nil {
		return nil, err
	}

	kinds := make([]paramKind, len(params))
	for i, p := range params {
		kind := lookupParam(p.key)
		if kind == paramUnknown {
			return nil, fmt.Errorf("kingbase: unknown configuration parameter %q", p.key)
		}
		kinds[i] = kind
	}
	// Duplicate normalized names use the last input occurrence, so an earlier
	// invalid value must not reject a later valid one.
	last := make(map[paramKind]int, len(params))
	for i, kind := range kinds {
		last[kind] = i
	}
	explicit := make(map[paramKind]bool, len(last))
	for i, kind := range kinds {
		if last[kind] != i {
			continue
		}
		// Startup parameters are NUL-terminated on the wire: a NUL would
		// truncate the packet and could inject extra parameters.
		if strings.IndexByte(params[i].value, 0) >= 0 {
			return nil, fmt.Errorf("kingbase: configuration parameter %q contains a NUL byte", params[i].key)
		}
		if err := cfg.apply(kind, params[i].value); err != nil {
			return nil, err
		}
		explicit[kind] = true
	}
	if err := cfg.applyEnvironment(explicit); err != nil {
		return nil, err
	}
	if err := cfg.validate(explicit); err != nil {
		return nil, err
	}
	cfg.parsed = true
	return cfg, nil
}

// prepare applies the invariants every configuration must satisfy before a
// connection is attempted: the documented defaults for fields a hand-built
// Config left alone, rejection of values that would truncate or inject a startup
// parameter, and the same normalization and validation the DSN path performs.
//
// A configuration that already went through ParseConfig is complete: it carries
// its own explicit/environment decision, so prepare never re-reads KINGBASE_*
// (doing so would let the environment overwrite an explicit DSN value, or even
// downgrade TLS). Every public entry point calls prepare, so no path can skip a
// check the parser enforces. The explicit set is always rebuilt from the
// configuration's own fields, so a caller that changes a parsed field is
// validated exactly as if it had supplied that field initially.
func (c *Config) prepare() error {
	explicit := make(map[paramKind]bool, 16)
	// The caller's own fields win over the environment, exactly as a DSN value
	// does; the environment only fills what is still absent.
	c.markExplicitFields(explicit)
	if !c.parsed {
		if err := c.applyEnvironment(explicit); err != nil {
			return err
		}
		c.applyDefaults()
	}
	// An unset TLS mode takes the documented default rather than silently
	// selecting plaintext. A parsed Config already holds a concrete mode, so
	// this only fires for a field the caller left alone.
	if c.SSLMode == SSLModeUnspecified {
		c.SSLMode = SSLRequire
	}
	if c.KeepAlivesIdle < 0 {
		return fmt.Errorf("kingbase: keepalives_idle must not be negative")
	}
	if c.ConnectTimeout < 0 {
		// A negative budget would silently remove the whole-connect ceiling;
		// the DSN path rejects it in apply().
		return fmt.Errorf("kingbase: connect_timeout must not be negative")
	}
	if !isUTF8(c.ClientEncoding) {
		// The DSN path rejects an unsupported encoding in apply(); the
		// programmatic path must not accept one it silently ignores.
		return fmt.Errorf("kingbase: unsupported client_encoding %q (only UTF8 is implemented)", c.ClientEncoding)
	}
	c.ClientEncoding = encodingUTF8
	for _, field := range []struct{ name, value string }{
		{startupUser, c.User},
		{startupDatabase, c.Database},
		{"password", c.Password},
		{"application_name", c.ApplicationName},
		{"fallback_application_name", c.FallbackApplicationName},
		{"options", c.Options},
		{"search_path", c.SearchPath},
	} {
		// Startup parameters are NUL-terminated on the wire: a NUL would
		// truncate the packet and could inject extra parameters.
		if strings.IndexByte(field.value, 0) >= 0 {
			return fmt.Errorf("kingbase: configuration parameter %q contains a NUL byte", field.name)
		}
	}
	return c.validate(explicit)
}

// applyDefaults fills the documented defaults for a hand-built Config so the
// programmatic path behaves like the DSN path.
func (c *Config) applyDefaults() {
	if c.Network == "" {
		c.Network = networkTCP
	}
	if c.Port == 0 && len(c.Ports) == 0 {
		c.Port = defaultPort
	}
	if c.Port == 0 && len(c.Ports) > 0 {
		c.Port = c.Ports[0]
	}
	if c.ClientEncoding == "" {
		c.ClientEncoding = encodingUTF8
	}
	if !c.KeepAlivesSet {
		c.KeepAlives = true
		c.KeepAlivesSet = true
	}
}

// markExplicitFields records the caller-supplied fields so the environment
// fallback cannot overwrite them and validation sees them as explicit. A bool
// field has no separate "unset" state, so only its true value marks it.
func (c *Config) markExplicitFields(explicit map[paramKind]bool) {
	if c.Host != "" || len(c.Hosts) > 0 {
		explicit[paramHost] = true
	}
	if c.Port != 0 || len(c.Ports) > 0 {
		explicit[paramPort] = true
	}
	if c.User != "" {
		explicit[paramUser] = true
	}
	if c.Password != "" {
		explicit[paramPassword] = true
	}
	if c.Database != "" {
		explicit[paramDatabase] = true
	}
	if c.CompatibilityMode != ModeAuto {
		explicit[paramCompatibilityMode] = true
	}
	if c.SSLMode != SSLModeUnspecified {
		explicit[paramSSLMode] = true
	}
	if c.SSLCert != "" {
		explicit[paramSSLCert] = true
	}
	if c.SSLKey != "" {
		explicit[paramSSLKey] = true
	}
	if c.SSLRootCert != "" {
		explicit[paramSSLRootCert] = true
	}
	if c.ApplicationName != "" {
		explicit[paramApplicationName] = true
	}
	if c.FallbackApplicationName != "" {
		explicit[paramFallbackApplicationName] = true
	}
	if c.Options != "" {
		explicit[paramOptions] = true
	}
	if c.SearchPath != "" {
		explicit[paramSearchPath] = true
	}
	if c.ConnectTimeout != 0 {
		explicit[paramConnectTimeout] = true
	}
	if c.TargetSessionAttrs != TargetSessionAny {
		explicit[paramTargetSessionAttrs] = true
	}
	if c.ClientEncoding != "" {
		explicit[paramClientEncoding] = true
	}
	if c.KeepAlivesSet {
		explicit[paramKeepalives] = true
	}
	if c.KeepAlivesIdle > 0 {
		explicit[paramKeepalivesIdle] = true
	}
	if c.BinaryParameters {
		explicit[paramBinaryParameters] = true
	}
	if c.DisablePreparedBinaryResult {
		explicit[paramDisablePreparedBinaryResult] = true
	}
	if c.GetLastInsertID {
		explicit[paramGetLastInsertID] = true
	}
	// WireProtocol has no unset state (WirePG is the zero value), so the
	// environment may still fill it; a value the driver cannot honour then
	// fails in validate() instead of changing behaviour silently.
}

// environmentPrefix marks the driver's fallback environment variables.
const environmentPrefix = "KINGBASE_"

// applyEnvironment fills parameters the DSN did not set from KINGBASE_*
// variables. An explicit DSN value always wins, including an empty password.
// Names match case-insensitively; aliases for one parameter must agree, and
// application order is the sorted variable name so diagnostics are stable.
func (c *Config) applyEnvironment(explicit map[paramKind]bool) error {
	type entry struct {
		name  string
		kind  paramKind
		value string
	}
	var entries []entry
	for _, item := range os.Environ() {
		name, value, ok := strings.Cut(item, "=")
		if !ok || len(name) <= len(environmentPrefix) || !strings.EqualFold(name[:len(environmentPrefix)], environmentPrefix) {
			continue
		}
		kind := lookupParam(name[len(environmentPrefix):])
		if kind == paramUnknown {
			// Unrelated KINGBASE_* variables are ignored like an absent value.
			continue
		}
		entries = append(entries, entry{name: name, kind: kind, value: value})
	}
	if len(entries) == 0 {
		return nil
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return strings.Compare(strings.ToUpper(a.name), strings.ToUpper(b.name))
	})
	values := make(map[paramKind]string, len(entries))
	names := make(map[paramKind]string, len(entries))
	for _, item := range entries {
		if previous, seen := values[item.kind]; seen {
			// Two aliases disagree only when they mean different values: a
			// case-only difference in an enum spelling normalizes to the same
			// setting, so it must not reject a working configuration.
			if !sameParameterValue(item.kind, previous, item.value) {
				return fmt.Errorf("kingbase: conflicting environment variables %s and %s", names[item.kind], item.name)
			}
			continue
		}
		values[item.kind] = item.value
		names[item.kind] = item.name
	}
	kinds := make([]paramKind, 0, len(values))
	for kind := range values {
		kinds = append(kinds, kind)
	}
	slices.SortFunc(kinds, func(a, b paramKind) int {
		return strings.Compare(names[a], names[b])
	})
	for _, kind := range kinds {
		if explicit[kind] {
			continue
		}
		value := values[kind]
		if strings.IndexByte(value, 0) >= 0 {
			return fmt.Errorf("kingbase: environment variable %s contains a NUL byte", names[kind])
		}
		if err := c.apply(kind, value); err != nil {
			return fmt.Errorf("kingbase: %s: %w", names[kind], err)
		}
		// A value supplied by the environment is just as explicit as a DSN
		// value: validation must see it, or a TLS downgrade would only be
		// rejected when the same setting came from the DSN.
		if explicit != nil {
			explicit[kind] = true
		}
	}
	return nil
}

// isURLDSN reports whether dsn begins with a valid URL scheme followed by
// "://". libpq values may legitimately contain "://" (a password, options or
// an application name), so the whole input is not judged by that substring
// alone.
// sameParameterValue compares two spellings of one parameter. Enum-valued
// parameters are case-insensitive and ignore underscores, so comparing their
// raw bytes would reject two aliases that select the same setting.
func sameParameterValue(kind paramKind, a, b string) bool {
	switch kind {
	case paramSSLMode:
		if left, err := parseSSLMode(a); err == nil {
			if right, err := parseSSLMode(b); err == nil {
				return left == right
			}
		}
	case paramCompatibilityMode:
		if left, err := parseCompatibilityMode(a); err == nil {
			if right, err := parseCompatibilityMode(b); err == nil {
				return left == right
			}
		}
	case paramWireProtocol:
		return strings.EqualFold(a, b)
	case paramTargetSessionAttrs:
		if left, err := parseTargetSessionAttrs(a); err == nil {
			if right, err := parseTargetSessionAttrs(b); err == nil {
				return left == right
			}
		}
	case paramKeepalives, paramBinaryParameters, paramDisablePreparedBinaryResult, paramGetLastInsertID:
		if left, err := parseBoolParameter("parameter", a); err == nil {
			if right, err := parseBoolParameter("parameter", b); err == nil {
				return left == right
			}
		}
	case paramClientEncoding:
		return isUTF8(a) && isUTF8(b)
	case paramConnectTimeout, paramKeepalivesIdle:
		if left, err := strconv.ParseInt(a, 10, 64); err == nil {
			if right, err := strconv.ParseInt(b, 10, 64); err == nil {
				return left == right
			}
		}
	}
	return a == b
}

func isURLDSN(dsn string) bool {
	schemeEnd := strings.Index(dsn, "://")
	if schemeEnd <= 0 {
		return false
	}
	for i := 0; i < schemeEnd; i++ {
		c := dsn[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

type parameter struct {
	key   string
	value string
}

type paramKind int

const (
	paramUnknown paramKind = iota
	paramHost
	paramPort
	paramUser
	paramPassword
	paramDatabase
	paramCompatibilityMode
	paramWireProtocol
	paramBinaryParameters
	paramDisablePreparedBinaryResult
	paramGetLastInsertID
	paramSSLMode
	paramSSLCert
	paramSSLKey
	paramSSLRootCert
	paramConnectTimeout
	paramApplicationName
	paramFallbackApplicationName
	paramClientEncoding
	paramOptions
	paramSearchPath
	paramKeepalives
	paramKeepalivesIdle
	paramKeepalivesInterval
	paramKeepalivesCount
	paramTargetSessionAttrs
)

// parameterKinds maps normalized parameter names to their meaning. Names are
// lowercased with all underscores removed; explicit aliases are listed here.
var parameterKinds = map[string]paramKind{
	"host":                        paramHost,
	"port":                        paramPort,
	"user":                        paramUser,
	"password":                    paramPassword,
	"dbname":                      paramDatabase,
	"compatibilitymode":           paramCompatibilityMode,
	"compatiblemode":              paramCompatibilityMode,
	"mode":                        paramCompatibilityMode,
	"databasemode":                paramCompatibilityMode,
	"wireprotocol":                paramWireProtocol,
	"binaryparameters":            paramBinaryParameters,
	"disablepreparedbinaryresult": paramDisablePreparedBinaryResult,
	"getlastinsertid":             paramGetLastInsertID,
	"getautoincrementid":          paramGetLastInsertID,
	"sslmode":                     paramSSLMode,
	"sslcert":                     paramSSLCert,
	"sslkey":                      paramSSLKey,
	"sslrootcert":                 paramSSLRootCert,
	"connecttimeout":              paramConnectTimeout,
	"applicationname":             paramApplicationName,
	"fallbackapplicationname":     paramFallbackApplicationName,
	"clientencoding":              paramClientEncoding,
	"options":                     paramOptions,
	"searchpath":                  paramSearchPath,
	"keepalives":                  paramKeepalives,
	"keepalivesidle":              paramKeepalivesIdle,
	"keepalivesinterval":          paramKeepalivesInterval,
	"keepalivescount":             paramKeepalivesCount,
	"targetsessionattrs":          paramTargetSessionAttrs,
}

func lookupParam(key string) paramKind {
	return parameterKinds[normalizeParamName(key)]
}

// normalizeParamName lowercases ASCII letters and removes underscores, so
// connect_timeout and connectTimeout collapse to the same name.
func normalizeParamName(key string) string {
	var b strings.Builder
	b.Grow(len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c == '_':
			continue
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (c *Config) apply(kind paramKind, value string) error {
	switch kind {
	case paramHost:
		c.Host = value
	case paramPort:
		ports, err := parsePortList(value)
		if err != nil {
			return err
		}
		c.Port = ports[0]
		if len(ports) > 1 {
			c.Ports = ports
		}
	case paramUser:
		c.User = value
	case paramPassword:
		c.Password = value
	case paramDatabase:
		c.Database = value
	case paramCompatibilityMode:
		mode, err := parseCompatibilityMode(value)
		if err != nil {
			return err
		}
		c.CompatibilityMode = mode
	case paramWireProtocol:
		switch strings.ToLower(value) {
		case "pg":
			c.WireProtocol = WirePG
		case modeMySQLName:
			return fmt.Errorf("kingbase: wireProtocol %q is not supported yet", value)
		default:
			return fmt.Errorf("kingbase: unknown wireProtocol %q (want pg or mysql)", value)
		}
	case paramBinaryParameters, paramDisablePreparedBinaryResult, paramGetLastInsertID:
		return c.applyBool(kind, value)
	case paramSSLMode, paramSSLCert, paramSSLKey, paramSSLRootCert:
		return c.applyTLS(kind, value)
	case paramConnectTimeout:
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds < 0 || seconds > maxConnectTimeoutSeconds {
			return fmt.Errorf("kingbase: invalid connect_timeout %q (want non-negative seconds)", value)
		}
		c.ConnectTimeout = time.Duration(seconds) * time.Second
	case paramApplicationName:
		c.ApplicationName = value
	case paramFallbackApplicationName:
		c.FallbackApplicationName = value
	case paramClientEncoding:
		switch strings.ToLower(value) {
		case "utf8", "utf-8":
			c.ClientEncoding = encodingUTF8
		default:
			return fmt.Errorf("kingbase: unsupported client_encoding %q (only UTF8 is implemented)", value)
		}
	case paramOptions:
		c.Options = value
	case paramSearchPath:
		c.SearchPath = value
	case paramKeepalives:
		return c.applyBool(kind, value)
	case paramKeepalivesIdle:
		return c.applyKeepAlivesIdle(value)
	case paramKeepalivesInterval, paramKeepalivesCount:
		return fmt.Errorf("kingbase: configuration parameter %q is not supported by this driver", paramName(kind))
	case paramTargetSessionAttrs:
		attrs, err := parseTargetSessionAttrs(value)
		if err != nil {
			return err
		}
		c.TargetSessionAttrs = attrs
	default:
		return fmt.Errorf("kingbase: unknown configuration parameter %q", paramName(kind))
	}
	return nil
}

func (c *Config) applyBool(kind paramKind, value string) error {
	name := paramName(kind)
	b, err := parseBoolParameter(name, value)
	if err != nil {
		return err
	}
	switch kind {
	case paramKeepalives:
		c.KeepAlives = b
		// A value from the environment is as explicit as a caller field: without
		// this flag applyDefaults would force the documented default back on.
		c.KeepAlivesSet = true
	case paramBinaryParameters:
		c.BinaryParameters = b
	case paramDisablePreparedBinaryResult:
		c.DisablePreparedBinaryResult = b
	case paramGetLastInsertID:
		c.GetLastInsertID = b
	}
	return nil
}

func (c *Config) applyTLS(kind paramKind, value string) error {
	switch kind {
	case paramSSLMode:
		mode, err := parseSSLMode(value)
		if err != nil {
			return err
		}
		c.SSLMode = mode
	case paramSSLCert:
		c.SSLCert = value
	case paramSSLKey:
		c.SSLKey = value
	case paramSSLRootCert:
		c.SSLRootCert = value
	}
	return nil
}

func paramName(kind paramKind) string {
	switch kind {
	case paramBinaryParameters:
		return "binary_parameters"
	case paramDisablePreparedBinaryResult:
		return "disable_prepared_binary_result"
	case paramGetLastInsertID:
		return "get_last_insert_id"
	case paramKeepalives:
		return "keepalives"
	case paramKeepalivesIdle:
		return "keepalives_idle"
	case paramKeepalivesInterval:
		return "keepalives_interval"
	case paramKeepalivesCount:
		return "keepalives_count"
	case paramTargetSessionAttrs:
		return "target_session_attrs"
	default:
		return unknownName
	}
}

// maxConnectTimeoutSeconds prevents a seconds-to-Duration multiplication
// overflow that would silently produce a negative (unlimited) budget.
const maxConnectTimeoutSeconds = int64(math.MaxInt64) / int64(time.Second)

func parseBoolParameter(name, value string) (bool, error) {
	switch strings.ToLower(value) {
	case "yes", textTrue, "on", "1":
		return true, nil
	case "no", textFalse, "off", "0":
		return false, nil
	default:
		return false, fmt.Errorf("kingbase: invalid %s %q (want yes or no)", name, value)
	}
}

// trimHostBrackets removes the brackets of an IPv6 literal written in the URL
// form, which the dialer would otherwise take as part of the address.
func trimHostBrackets(host string) string {
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

func (c *Config) validate(explicit map[paramKind]bool) error {
	if err := c.validateEnums(); err != nil {
		return err
	}
	if err := c.validateHosts(explicit); err != nil {
		return err
	}
	if c.Database == "" {
		// An empty database name falls back to the user name. This is the
		// libpq convention; explicit empties are meaningful for values such as
		// password, options and application_name, not for the database.
		c.Database = c.User
	}
	return nil
}

// validateEnums rejects a network, TLS policy, compatibility mode or port the
// driver cannot honour instead of dialling with it.
func (c *Config) validateEnums() error {
	switch c.Network {
	case "":
		// A programmatically built configuration need not spell out the
		// default network.
		c.Network = networkTCP
	case networkTCP, networkUnix:
	default:
		return fmt.Errorf("kingbase: unknown network %q (want tcp or unix)", c.Network)
	}
	if c.SSLMode < SSLModeUnspecified || c.SSLMode > SSLVerifyFull {
		return fmt.Errorf("kingbase: invalid sslmode value %d", int(c.SSLMode))
	}
	if c.CompatibilityMode < ModeAuto || c.CompatibilityMode > ModeSQLServer {
		return fmt.Errorf("kingbase: invalid compatibilityMode value %d", int(c.CompatibilityMode))
	}
	if c.TargetSessionAttrs < TargetSessionAny || c.TargetSessionAttrs > TargetSessionReadOnly {
		// An out-of-range policy would otherwise be silently unenforced, which
		// turns a routing requirement into a fail-open default.
		return fmt.Errorf("kingbase: invalid targetSessionAttrs value %d", int(c.TargetSessionAttrs))
	}
	if c.WireProtocol != WirePG && c.WireProtocol != WireMySQL {
		return fmt.Errorf("kingbase: invalid wireProtocol value %d", int(c.WireProtocol))
	}
	for _, port := range append([]int{c.Port}, c.Ports...) {
		if port < 1 || port > 65535 {
			return fmt.Errorf("kingbase: port %d is out of range", port)
		}
	}
	return nil
}

// validateHosts normalizes the configured hosts and checks the TLS posture
// against them, so an unsupported combination fails before dialling.
func (c *Config) validateHosts(explicit map[paramKind]bool) error {
	if c.Host != "" {
		hosts := strings.Split(c.Host, ",")
		for i := range hosts {
			// A bracketed IPv6 literal is accepted in the key=value form as well
			// as the URL form, so the dial address is never doubled.
			hosts[i] = trimHostBrackets(hosts[i])
		}
		if len(hosts) > 1 {
			c.Hosts = hosts
		}
		c.Host = hosts[0]
	}
	// Hosts holds every candidate, whichever field supplied it, so the per-host
	// checks below cannot be skipped by populating the list directly.
	hosts := c.Hosts
	if len(hosts) == 0 {
		if c.Host == "" {
			// An explicit empty host uses the local default, matching libpq's
			// local behavior without implicitly selecting a socket.
			c.Host = "localhost"
		}
		hosts = []string{c.Host}
	}
	for i, host := range hosts {
		host = trimHostBrackets(host)
		if host == "" || strings.ContainsAny(host, " \t\r\n") {
			return fmt.Errorf("kingbase: invalid host %q", host)
		}
		if strings.IndexByte(host, 0) >= 0 {
			return fmt.Errorf("kingbase: host contains a NUL byte")
		}
		if strings.HasPrefix(host, "/") && len(hosts) > 1 {
			return fmt.Errorf("kingbase: a unix socket host cannot be combined with other hosts")
		}
		hosts[i] = host
	}
	if len(c.Hosts) > 0 {
		c.Hosts = hosts
		c.Host = hosts[0]
	}
	hostCount := len(hosts)
	if len(c.Ports) > hostCount {
		return fmt.Errorf("kingbase: %d ports cannot be matched to %d hosts", len(c.Ports), hostCount)
	}
	if strings.HasPrefix(c.Host, "/") {
		if runtime.GOOS == "windows" {
			return fmt.Errorf("kingbase: unix sockets are not supported on windows")
		}
		c.Network = networkUnix
		if explicit[paramSSLMode] && c.SSLMode != SSLDisable {
			return fmt.Errorf("kingbase: sslmode %q cannot be used with a unix socket", c.SSLMode)
		}
		if explicit[paramSSLCert] || explicit[paramSSLKey] || explicit[paramSSLRootCert] {
			return fmt.Errorf("kingbase: TLS material cannot be used with a unix socket")
		}
		c.SSLMode = SSLDisable
	} else {
		if c.Network == networkUnix {
			// A unix socket directory is derived from the host, so an explicit
			// network with a TCP host would build a nonsense socket path.
			return fmt.Errorf("kingbase: network %q requires a host paths starting with /", networkUnix)
		}
		if c.SSLMode == SSLDisable && (c.SSLCert != "" || c.SSLKey != "" || c.SSLRootCert != "") {
			// Explicit TLS material must not be silently ignored.
			return fmt.Errorf("kingbase: TLS material requires sslmode require, verify-ca or verify-full")
		}
	}
	return nil
}

// parseURLDSN converts a kingbase/postgres/postgresql URL into an ordered
// parameter list: authority fields first, then query fields so that query
// values override them.
func parseURLDSN(dsn string) ([]parameter, error) {
	// A host list carries one comma-separated host per element, with an optional
	// port each. Go's URL parser has no such form: it either rejects the
	// authority outright (IPv6 literals) or folds the whole list into one host
	// and takes the last port, so the list is split here and replaced by a
	// placeholder host before the rest of the URL is parsed.
	if authority, hostPart, ok := splitURLAuthority(dsn); ok {
		if strings.Contains(hostPart, ",") {
			return parseURLListDSN(dsn, authority, hostPart)
		}
		if unbracketedIPv6(hostPart) {
			return nil, fmt.Errorf("kingbase: invalid DSN URL: an IPv6 address must be bracketed")
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		// url.Error quotes the whole input, which would echo the password.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("kingbase: invalid DSN URL: %w", urlErr.Err)
		}
		return nil, fmt.Errorf("kingbase: invalid DSN URL: %w", err)
	}
	switch u.Scheme {
	case "kingbase", "postgres", "postgresql":
	default:
		return nil, fmt.Errorf("kingbase: unsupported DSN scheme %q", u.Scheme)
	}

	var params []parameter
	if u.User != nil {
		params = append(params, parameter{key: "user", value: u.User.Username()})
		if password, ok := u.User.Password(); ok {
			params = append(params, parameter{key: "password", value: password})
		}
	}
	if host := u.Hostname(); host != "" {
		params = append(params, parameter{key: "host", value: host})
	}
	if port := u.Port(); port != "" {
		params = append(params, parameter{key: "port", value: port})
	}
	if database := strings.TrimPrefix(u.Path, "/"); database != "" {
		params = append(params, parameter{key: "dbname", value: database})
	}
	query, err := parseQuery(u.RawQuery)
	if err != nil {
		return nil, err
	}
	return append(params, query...), nil
}

// splitURLAuthority returns the scheme-qualified authority text, its host part
// (the authority without userinfo) and whether the DSN has one at all.
func splitURLAuthority(dsn string) (authority, hostPart string, ok bool) {
	schemeEnd := strings.Index(dsn, "://")
	if schemeEnd <= 0 {
		return "", "", false
	}
	rest := dsn[schemeEnd+3:]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	authority = rest[:end]
	hostPart = authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		hostPart = authority[at+1:]
	}
	return authority, hostPart, true
}

// unbracketedIPv6 reports a bare IPv6 literal in a URL authority, which the URL
// parser would otherwise split at the last colon and accept as a bogus
// host/port pair instead of rejecting.
func unbracketedIPv6(hostPart string) bool {
	return strings.Count(hostPart, ":") > 1 && !strings.HasPrefix(hostPart, "[")
}

// parseURLListDSN parses a URL whose authority carries a host list. The host
// part is replaced by a placeholder so url.Parse still validates the userinfo,
// path and query, and the real endpoints are substituted afterwards.
func parseURLListDSN(dsn, authority, hostPart string) ([]parameter, error) {
	hosts, ports, err := parseURLAuthority(hostPart)
	if err != nil {
		return nil, err
	}
	placeholder := authority[:len(authority)-len(hostPart)] + "h"
	u, err := url.Parse(strings.Replace(dsn, "://"+authority, "://"+placeholder, 1))
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("kingbase: invalid DSN URL: %w", urlErr.Err)
		}
		return nil, fmt.Errorf("kingbase: invalid DSN URL: %w", err)
	}
	switch u.Scheme {
	case "kingbase", "postgres", "postgresql":
	default:
		return nil, fmt.Errorf("kingbase: unsupported DSN scheme %q", u.Scheme)
	}

	var params []parameter
	if u.User != nil {
		params = append(params, parameter{key: "user", value: u.User.Username()})
		if password, ok := u.User.Password(); ok {
			params = append(params, parameter{key: "password", value: password})
		}
	}
	params = append(params, parameter{key: "host", value: strings.Join(hosts, ",")})
	if len(ports) > 0 {
		portText := make([]string, len(ports))
		for i, port := range ports {
			portText[i] = strconv.Itoa(port)
		}
		params = append(params, parameter{key: "port", value: strings.Join(portText, ",")})
	}
	if database := strings.TrimPrefix(u.Path, "/"); database != "" {
		params = append(params, parameter{key: "dbname", value: database})
	}
	query, err := parseQuery(u.RawQuery)
	if err != nil {
		return nil, err
	}
	return append(params, query...), nil
}

// parseURLAuthority splits a URL authority into its host list and its port
// list. A port must be given for every host or for none, because a partial list
// would silently attach one host's port to another. IPv6 literals stay
// bracketed in the DSN but are returned without brackets.
func parseURLAuthority(authority string) ([]string, []int, error) {
	if authority == "" {
		return nil, nil, nil
	}
	parts := strings.Split(authority, ",")
	hosts := make([]string, len(parts))
	ports := make([]int, len(parts))
	withPort := 0
	for i, part := range parts {
		host, port, err := splitHostPort(part)
		if err != nil {
			return nil, nil, err
		}
		host, err = url.PathUnescape(host)
		if err != nil {
			return nil, nil, fmt.Errorf("kingbase: invalid escaped host %q in the DSN URL: %w", part, err)
		}
		hosts[i] = host
		ports[i] = port
		if port != 0 {
			withPort++
		}
	}
	if withPort == 0 {
		return hosts, nil, nil
	}
	if withPort != len(parts) {
		return nil, nil, fmt.Errorf("kingbase: a URL host list must name a port for every host or for none")
	}
	return hosts, ports, nil
}

// splitHostPort parses one authority element, returning zero for a missing
// port.
func splitHostPort(part string) (string, int, error) {
	if strings.HasPrefix(part, "[") {
		end := strings.IndexByte(part, ']')
		if end < 0 {
			return "", 0, fmt.Errorf("kingbase: invalid host %q in the DSN URL", part)
		}
		host := part[1:end]
		rest := part[end+1:]
		if rest == "" {
			return host, 0, nil
		}
		if !strings.HasPrefix(rest, ":") {
			return "", 0, fmt.Errorf("kingbase: invalid host %q in the DSN URL", part)
		}
		port, err := parseAuthorityPort(rest[1:], part)
		return host, port, err
	}
	// A bare IPv6 literal without brackets is not a valid URL authority: the
	// last colon would read as a port separator, so `::1` would become host
	// ":" port 1. Reject any unbracketed element with more than one colon
	// instead of treating address text as a port.
	if strings.Count(part, ":") > 1 {
		return "", 0, fmt.Errorf("kingbase: invalid host %q in the DSN URL (bracket IPv6 addresses)", part)
	}
	colon := strings.LastIndexByte(part, ':')
	if colon < 0 {
		if part == "" {
			return "", 0, fmt.Errorf("kingbase: empty host in the DSN URL")
		}
		return part, 0, nil
	}
	port, err := parseAuthorityPort(part[colon+1:], part)
	if err != nil {
		return "", 0, err
	}
	return part[:colon], port, nil
}

func parseAuthorityPort(text, whole string) (int, error) {
	port, err := strconv.Atoi(text)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("kingbase: invalid port in the DSN URL host %q", whole)
	}
	return port, nil
}

// parseQuery decodes URL query pairs in input order. Parsing it by hand keeps
// the global order needed by last-occurrence-wins duplicate semantics and by
// alias collisions such as compatibilityMode followed by mode.
func parseQuery(raw string) ([]parameter, error) {
	if raw == "" {
		return nil, nil
	}
	var params []parameter
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		rawKey, rawValue, hasValue := strings.Cut(pair, "=")
		if !hasValue {
			// A bare key would otherwise become an explicit empty value, which
			// silently changes settings such as sslmode or password.
			return nil, fmt.Errorf("kingbase: DSN query parameter %q has no value", pair)
		}
		// QueryUnescape applies form encoding, where "+" means a space. In a
		// URI query it is a literal plus, which is what a password may contain,
		// so both halves are unescaped with path semantics (the same rule the
		// authority form uses).
		key, err := url.PathUnescape(rawKey)
		if err != nil {
			return nil, fmt.Errorf("kingbase: invalid DSN query parameter name %q: %w", rawKey, err)
		}
		value, err := url.PathUnescape(rawValue)
		if err != nil {
			return nil, fmt.Errorf("kingbase: invalid value for DSN query parameter %q: %w", key, err)
		}
		params = append(params, parameter{key: key, value: value})
	}
	return params, nil
}

// parseKeyValueDSN parses libpq form key=value pairs separated by whitespace.
// A value is quoted with single quotes or backslash-escaped to preserve
// spaces and explicit empty strings.
func parseKeyValueDSN(dsn string) ([]parameter, error) {
	var params []parameter
	rest := dsn
	for {
		rest = strings.TrimLeft(rest, " \t\n\r")
		if rest == "" {
			return params, nil
		}
		key, value, remain, err := parseKeyValuePair(rest)
		if err != nil {
			return nil, err
		}
		params = append(params, parameter{key: key, value: value})
		rest = remain
	}
}

func parseKeyValuePair(s string) (key, value, rest string, err error) {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		// Never quote the input here: it may contain a credential.
		return "", "", "", fmt.Errorf("kingbase: invalid key=value DSN: expected key=value")
	}
	key = s[:eq]
	if strings.ContainsAny(key, " \t\n\r") {
		return "", "", "", fmt.Errorf("kingbase: invalid DSN parameter name %q", key)
	}
	value, rest, err = parseKeyValueValue(s[eq+1:])
	if err != nil {
		return "", "", "", err
	}
	return key, value, rest, nil
}

func parseKeyValueValue(s string) (value, rest string, err error) {
	var b strings.Builder
	quoted := false
	i := 0
	if i < len(s) && s[i] == '\'' {
		quoted = true
		i++
	}
	for i < len(s) {
		c := s[i]
		switch {
		case c == '\\':
			if i+1 >= len(s) {
				return "", "", fmt.Errorf("kingbase: trailing backslash in DSN value")
			}
			b.WriteByte(s[i+1])
			i += 2
		case quoted && c == '\'':
			return b.String(), s[i+1:], nil
		case !quoted && (c == ' ' || c == '\t' || c == '\n' || c == '\r'):
			return b.String(), s[i:], nil
		default:
			b.WriteByte(c)
			i++
		}
	}
	if quoted {
		return "", "", fmt.Errorf("kingbase: unterminated quoted DSN value")
	}
	return b.String(), "", nil
}

func (c *Config) applyKeepAlivesIdle(value string) error {
	seconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seconds < 0 || seconds > maxConnectTimeoutSeconds {
		return fmt.Errorf("kingbase: invalid keepalives_idle %q (want non-negative seconds)", value)
	}
	c.KeepAlivesIdle = time.Duration(seconds) * time.Second
	return nil
}

// parsePortList parses one port or a comma-separated port list.
func parsePortList(value string) ([]int, error) {
	fields := strings.Split(value, ",")
	ports := make([]int, 0, len(fields))
	for _, field := range fields {
		port, err := strconv.Atoi(field)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("kingbase: invalid port %q", value)
		}
		ports = append(ports, port)
	}
	return ports, nil
}

// endpoint is one candidate physical endpoint in configuration order.
type endpoint struct {
	network string
	address string
	host    string
}

// endpoints expands the configured host and port lists into ordered candidates.
// A shorter list repeats its last entry; validation rejects empty host entries.
func (c *Config) endpoints() []endpoint {
	hosts, ports := c.Hosts, c.Ports
	if len(hosts) == 0 {
		hosts = []string{c.Host}
	}
	if len(ports) == 0 {
		ports = []int{c.Port}
	}
	count := len(hosts)
	endpoints := make([]endpoint, count)
	for i := range endpoints {
		host := hosts[min(i, len(hosts)-1)]
		port := ports[min(i, len(ports)-1)]
		endpoints[i] = c.endpoint(host, port)
	}
	return endpoints
}

// endpoint resolves one host and port to a dial address. A host starting with
// "/" is a unix socket directory and is only accepted for a single endpoint.
func (c *Config) endpoint(host string, port int) endpoint {
	if c.Network == networkUnix {
		return endpoint{network: networkUnix, address: host + "/.s.PGSQL." + strconv.Itoa(port), host: host}
	}
	return endpoint{network: networkTCP, address: net.JoinHostPort(host, strconv.Itoa(port)), host: host}
}
