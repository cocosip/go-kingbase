package kingbase

import (
	"crypto/md5" //nolint:gosec // MD5 is the documented PostgreSQL MD5 auth method.
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cocosip/go-kingbase/internal/auth"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// conn is one physical connection. Its configuration, mode and catalog are
// immutable after Connect; concurrent use is serialized by database/sql.
type conn struct {
	cfg *Config
	// netEndpoint is the endpoint this connection actually reached; cancel
	// requests must return to the same host rather than the first configured one.
	netEndpoint endpoint
	netConn     net.Conn
	reader      *wire.Reader
	writer      *wire.Writer

	// params holds the server-reported session settings. paramsMu guards it and
	// the session-zone cache: the COPY completion reader reports parameters on
	// its own goroutine while the owning goroutine reads them.
	paramsMu sync.Mutex
	params   map[string]string
	// mode is the effective compatibility mode after discovery: the validated
	// server report, or an explicit declaration labelled as unverified.
	mode             CompatibilityMode
	modeSource       ModeSource
	modeVerified     bool
	release          string
	releaseTruncated bool
	identityStatus   IdentityStatus
	identityCause    string
	backendPID       uint32
	backendSecret    uint32
	// authenticated records that the server accepted the startup credentials.
	// A connection that never saw AuthenticationOk is not published.
	authenticated bool
	txStatus      byte
	catalog       *typeCatalog
	catalogStatus CatalogStatus
	catalogCause  string
	nextStmtID    int
	// commandSent records that a request was written, so a later failure is
	// execution-uncertain rather than safely retryable.
	commandSent bool
	// copyMu guards activeCopy, the COPY FROM STDIN stream that owns the wire
	// while it is open.
	copyMu     sync.Mutex
	activeCopy *copyIn
	// rowsMu guards activeRows, the result set database/sql may still hold. A
	// command issued while it is open finishes that result first, so the wire is
	// back at ReadyForQuery instead of leaving a stray terminator behind.
	rowsMu     sync.Mutex
	activeRows resultOwner
	// stopWatch cancels the per-command context watcher that interrupts a
	// stalled socket after cancellation.
	stopWatch func() bool

	// inNotice counts running notice handlers on the protocol reader; the
	// counter is atomic because COPY completes on a separate goroutine.
	inNotice atomic.Int32
	// backgroundReader marks a reader owned by a goroutine other than the
	// command caller (COPY completion or a Listener), so a notice handler panic
	// records its failure there instead of mutating connection state up to a
	// concurrent owner and crashing the process.
	backgroundReader atomic.Bool
	// sessionDirty records that a command may have changed session state the
	// next checkout must reset before the connection reaches another user.
	sessionDirty atomic.Bool
	// stmtEpoch advances when a statement can remove the server-side prepared
	// statements; stmt handles from an older epoch return driver.ErrBadConn
	// before sending, so database/sql can re-prepare them on a fresh connection.
	stmtEpoch atomic.Uint64
	// noticeDropped records a notification consumed by a command's response:
	// only a Listener can deliver one, and only after it owns the wire.
	noticeDropped atomic.Bool

	// sessionZone caches the server-reported session timezone so zone-less
	// timestamptz text on listeners that omit the offset (measured MySQL mode)
	// resolves to the intended instant instead of being guessed as UTC.
	sessionZone     *time.Location
	sessionZoneName string
	sessionZoneErr  bool
}

// sessionTimeZoneParameter is the startup parameter that reports the session
// timezone; the listener also repeats an uppercase TIME_ZONE alias.
const sessionTimeZoneParameter = "TimeZone"

// A session that grows without a bound would let a server add memory one frame
// at a time; real deployments report a few dozen small settings.
const (
	maxSessionParameters     = 256
	maxSessionParameterBytes = 1 << 20
	// maxSessionParameterNameBytes bounds a ParameterStatus name: server GUC
	// names are far shorter, so a longer one is malformed or hostile.
	maxSessionParameterNameBytes = 64
)

// parameter returns one server-reported session setting.
func (c *conn) parameter(name string) (string, bool) {
	c.paramsMu.Lock()
	defer c.paramsMu.Unlock()
	value, ok := c.params[name]
	return value, ok
}

// setParameter records one server-reported session setting and invalidates the
// cached session zone when the server changes it.
func (c *conn) setParameter(name, value string) error {
	c.paramsMu.Lock()
	defer c.paramsMu.Unlock()
	if len(name) > maxSessionParameterNameBytes {
		return fmt.Errorf("kingbase: server reported a %d-byte session parameter name", len(name))
	}
	if _, exists := c.params[name]; !exists && len(c.params) >= maxSessionParameters {
		return fmt.Errorf("kingbase: server reported more than %d session parameters", maxSessionParameters)
	}
	if len(value) > maxSessionParameterBytes {
		return fmt.Errorf("kingbase: server reported a %d-byte value for session parameter %s",
			len(value), boundedValue(name))
	}
	c.params[name] = value
	if name == sessionTimeZoneParameter || name == "TIME_ZONE" {
		c.sessionZoneName = ""
		c.sessionZone = nil
		c.sessionZoneErr = false
	}
	return nil
}

// sessionLocation returns the server-reported session timezone, or nil when the
// listener did not report a loadable zone. A nil result keeps an offset-less
// timestamptz value an explicit conversion error rather than a fabricated one.
func (c *conn) sessionLocation() *time.Location {
	c.paramsMu.Lock()
	defer c.paramsMu.Unlock()
	name := c.params[sessionTimeZoneParameter]
	if name == "" {
		name = c.params["TIME_ZONE"]
	}
	if name == "" {
		return nil
	}
	if c.sessionZoneName == name {
		if c.sessionZoneErr {
			return nil
		}
		return c.sessionZone
	}
	zone, err := time.LoadLocation(name)
	c.sessionZoneName = name
	if err != nil {
		c.sessionZoneErr = true
		c.sessionZone = nil
		return nil
	}
	c.sessionZoneErr = false
	c.sessionZone = zone
	return zone
}

var _ driver.Conn = (*conn)(nil)

// handshake performs the PG startup exchange through ReadyForQuery. It is
// bounded by the connection deadline installed by Connect.
func (c *conn) handshake() error {
	if err := c.writer.WriteStartup(wire.EncodeStartupPayload(startupParameters(c.cfg))); err != nil {
		return fmt.Errorf("kingbase: send startup packet: %w", err)
	}
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			return fmt.Errorf("kingbase: startup: %w", err)
		}
		switch typ {
		case wire.MsgAuthentication:
			if err := c.handleAuthentication(payload); err != nil {
				return err
			}
		case wire.MsgParameterStatus:
			name, value, err := wire.DecodeParameterStatus(payload)
			if err != nil {
				return fmt.Errorf("kingbase: malformed ParameterStatus: %w", err)
			}
			if err := c.setParameter(name, value); err != nil {
				return err
			}
		case wire.MsgBackendKeyData:
			pid, secret, err := wire.DecodeBackendKeyData(payload)
			if err != nil {
				return fmt.Errorf("kingbase: malformed BackendKeyData: %w", err)
			}
			c.backendPID, c.backendSecret = pid, secret
		case wire.MsgNoticeResponse:
			if err := c.dispatchNotice(payload); err != nil {
				return err
			}
		case wire.MsgErrorResponse:
			return serverError(payload)
		case wire.MsgReadyForQuery:
			if !c.authenticated {
				return fmt.Errorf("kingbase: server completed startup without authenticating the session")
			}
			if err := c.setTxStatus(payload); err != nil {
				return err
			}
			return c.validateStartup()
		case wire.MsgNegotiateProtocolLevel:
			return fmt.Errorf("kingbase: server does not support protocol 3.0")
		default:
			return fmt.Errorf("kingbase: unexpected message %q during startup", typ)
		}
	}
}

func (c *conn) handleAuthentication(payload []byte) error {
	request, err := wire.DecodeAuthentication(payload)
	if err != nil {
		return fmt.Errorf("kingbase: malformed authentication request: %w", err)
	}
	switch request.Code {
	case wire.AuthOK:
		c.authenticated = true
		return nil
	case wire.AuthCleartext:
		if c.cfg.Password == "" {
			return fmt.Errorf("kingbase: server requires a password but none is configured")
		}
		return c.writePassword(c.cfg.Password)
	case wire.AuthMD5:
		if c.cfg.Password == "" {
			return fmt.Errorf("kingbase: server requires a password but none is configured")
		}
		return c.writePassword(md5Response(c.cfg.User, c.cfg.Password, request.Salt))
	case wire.AuthSASL:
		if c.cfg.Password == "" {
			return fmt.Errorf("kingbase: server requires a password but none is configured")
		}
		return c.authenticateSCRAM(request.Mechanisms)
	case wire.AuthSM3:
		if c.cfg.Password == "" {
			return fmt.Errorf("kingbase: server requires a password but none is configured")
		}
		if len(request.Salt) != 4 {
			return fmt.Errorf("kingbase: malformed SM3 challenge")
		}
		return c.writePassword(auth.SM3PasswordResponse(c.cfg.User, c.cfg.Password, request.Salt))
	case wire.AuthSASLContinue, wire.AuthSASLFinal:
		return fmt.Errorf("kingbase: unexpected authentication request %d", request.Code)
	default:
		return fmt.Errorf("kingbase: unsupported authentication request %d", request.Code)
	}
}

// authenticateSCRAM runs the SCRAM-SHA-256 exchange. Channel binding is not
// offered by KingbaseES profiles that support this mechanism, so only the plain
// SCRAM-SHA-256 mechanism is accepted.
func (c *conn) authenticateSCRAM(mechanisms []string) error {
	if !slices.Contains(mechanisms, auth.SCRAMMechanism) {
		offered := make([]string, len(mechanisms))
		for i, mechanism := range mechanisms {
			offered[i] = boundedValue(mechanism)
		}
		return fmt.Errorf("kingbase: server offered SASL mechanisms %v, want %s", offered, auth.SCRAMMechanism)
	}
	client, err := auth.NewSCRAMClient(c.cfg.User, c.cfg.Password)
	if err != nil {
		return err
	}
	initial := client.ClientFirst()
	message := wire.EncodeSASLInitialResponse(auth.SCRAMMechanism, initial)
	if err := c.writer.WriteMessage(wire.MsgPassword, message); err != nil {
		return fmt.Errorf("kingbase: send SASL initial response: %w", err)
	}
	serverFirst, err := c.readSASLData(wire.AuthSASLContinue)
	if err != nil {
		return err
	}
	final, err := client.HandleServerFirst(serverFirst)
	if err != nil {
		return err
	}
	if err := c.writer.WriteMessage(wire.MsgPassword, wire.EncodeSASLResponse(final)); err != nil {
		return fmt.Errorf("kingbase: send SASL response: %w", err)
	}
	serverFinal, err := c.readSASLData(wire.AuthSASLFinal)
	if err != nil {
		return err
	}
	return client.VerifyServerFinal(serverFinal)
}

// readSASLData reads the next SASL authentication message and requires the
// expected authentication code. A server error is preserved verbatim.
func (c *conn) readSASLData(want int32) ([]byte, error) {
	// Notices may legally arrive between authentication exchanges, so the loop
	// keeps reading; it is bounded by the connect deadline armed by Connect.
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			return nil, fmt.Errorf("kingbase: read SASL response: %w", err)
		}
		switch typ {
		case wire.MsgAuthentication:
			request, err := wire.DecodeAuthentication(payload)
			if err != nil {
				return nil, fmt.Errorf("kingbase: malformed authentication request: %w", err)
			}
			if request.Code != want {
				return nil, fmt.Errorf("kingbase: unexpected authentication request %d, want %d", request.Code, want)
			}
			return request.Data, nil
		case wire.MsgNoticeResponse:
			if err := c.dispatchNotice(payload); err != nil {
				return nil, err
			}
		case wire.MsgErrorResponse:
			return nil, serverError(payload)
		default:
			return nil, fmt.Errorf("kingbase: unexpected message %q during SASL authentication", typ)
		}
	}
}

func (c *conn) writePassword(password string) error {
	if err := c.writer.WriteMessage(wire.MsgPassword, wire.EncodePasswordMessage(password)); err != nil {
		return fmt.Errorf("kingbase: send password: %w", err)
	}
	return nil
}

// md5Response computes the documented PostgreSQL MD5 password response.
func md5Response(user, password string, salt []byte) string {
	inner := md5.Sum([]byte(password + user))                               //nolint:gosec // Documented PG MD5 auth.
	outer := md5.Sum(append([]byte(hex.EncodeToString(inner[:])), salt...)) //nolint:gosec // Documented PG MD5 auth.
	return "md5" + hex.EncodeToString(outer[:])
}

// startupParameters builds the startup packet parameters. Only implemented
// runtime settings are forwarded; arbitrary keys are never passed through.
func startupParameters(cfg *Config) [][2]string {
	params := make([][2]string, 0, 6)
	params = append(params,
		[2]string{startupUser, cfg.User},
		[2]string{startupDatabase, cfg.Database},
		[2]string{startupEncoding, encodingUTF8},
		[2]string{dateStyleParameter, "ISO"},
	)
	applicationName := cfg.ApplicationName
	if applicationName == "" {
		applicationName = cfg.FallbackApplicationName
	}
	if applicationName != "" {
		params = append(params, [2]string{"application_name", applicationName})
	}
	if cfg.Options != "" {
		params = append(params, [2]string{"options", cfg.Options})
	}
	if cfg.SearchPath != "" {
		params = append(params, [2]string{"search_path", cfg.SearchPath})
	}
	return params
}

// maxDiagnosticValue bounds how much untrusted server text a diagnostic may
// echo back.
const maxDiagnosticValue = 64

// boundedValue renders untrusted server text for a diagnostic: control
// characters are replaced, the value is capped, and the result is quoted.
func boundedValue(value string) string {
	clean := make([]rune, 0, len(value))
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			r = '?'
		}
		clean = append(clean, r)
		if len(clean) == maxDiagnosticValue {
			return strconv.Quote(string(clean)) + "..."
		}
	}
	return strconv.Quote(string(clean))
}

// stringLiteralParameter is the session setting that changes how the server
// parses string literals. The driver has no verified lexer for the legacy mode,
// so an unverified value is rejected at connect and a mid-session change retires
// the connection: silently rewriting or reusing SQL under changed rules is not
// safe.
const stringLiteralParameter = "standard_conforming_strings"

// checkStringLiteralMode accepts only standard-conforming string literals.
func checkStringLiteralMode(value string) error {
	if strings.EqualFold(value, "on") {
		return nil
	}
	return fmt.Errorf("kingbase: session %s %s is not supported (only on)", stringLiteralParameter, boundedValue(value))
}

// dateStyleParameter selects the date rendering the text decoders understand:
// every date/timestamp decoder accepts the ISO layouts only, and a no-argument
// query returns text through the simple protocol.
const dateStyleParameter = "DateStyle"

// intervalStyleParameter selects the server's interval text spelling. The
// binary interval layout has no style field, so the prepared path requests
// binary results only when the server reports the postgres style; otherwise it
// asks for text, keeping direct and prepared values identical.
const intervalStyleParameter = "IntervalStyle"

func (c *conn) intervalBinaryVerified() bool {
	style, ok := c.parameter(intervalStyleParameter)
	return ok && strings.EqualFold(strings.TrimSpace(style), "postgres")
}

// checkDateStyle accepts only the ISO date style.
func checkDateStyle(value string) error {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(value)), "ISO") {
		return nil
	}
	return fmt.Errorf("kingbase: session %s %s is not supported (only ISO)", dateStyleParameter, boundedValue(value))
}

// validateStartup rejects startup states the driver cannot honour instead of
// silently corrupting data.
func (c *conn) validateStartup() error {
	// Both settings are required for the text decoders: without the reports the
	// driver cannot verify that the session speaks UTF8 and renders dates in the
	// ISO layouts it parses, so an unverified session is refused instead of
	// guessed.
	encoding, ok := c.parameter("client_encoding")
	if !ok {
		return fmt.Errorf("kingbase: server did not report client_encoding; cannot verify the UTF8 session encoding")
	}
	if !isUTF8(encoding) {
		return fmt.Errorf("kingbase: server client_encoding %s is not supported (only UTF8)", boundedValue(encoding))
	}
	literalMode, ok := c.parameter(stringLiteralParameter)
	if !ok {
		return fmt.Errorf("kingbase: server did not report %s; cannot verify SQL literal parsing", stringLiteralParameter)
	}
	if err := checkStringLiteralMode(literalMode); err != nil {
		return err
	}
	dateStyle, ok := c.parameter(dateStyleParameter)
	if !ok {
		return fmt.Errorf("kingbase: server did not report DateStyle; cannot verify the ISO date rendering")
	}
	if err := checkDateStyle(dateStyle); err != nil {
		return err
	}
	if c.txStatus != wire.StatusIdle {
		return fmt.Errorf("kingbase: connection started in transaction state %q", c.txStatus)
	}
	return nil
}

func isUTF8(encoding string) bool {
	switch strings.ToLower(encoding) {
	case "utf8", "utf-8":
		return true
	default:
		return false
	}
}

// Close terminates the physical connection. It never retries commands.
func (c *conn) Close() error {
	if c.netConn == nil {
		return nil
	}
	// A command abandoned without endCommand may still hold a watcher; stop it
	// so a later context cancellation cannot dial a cancel request for a dead
	// backend.
	if c.stopWatch != nil {
		c.stopWatch()
		c.stopWatch = nil
	}
	// Terminate is best effort and bounded, so Close cannot block on a wedged
	// peer; the socket is closed regardless.
	_ = c.netConn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = c.writer.WriteMessage(wire.MsgTerminate, nil)
	err := c.netConn.Close()
	c.netConn = nil
	if err != nil {
		return fmt.Errorf("kingbase: close: %w", err)
	}
	return nil
}
