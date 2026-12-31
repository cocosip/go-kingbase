package kingbase

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/wire"
)

// This file covers the COPY branches the round-trip tests in copy_test.go do
// not reach: the option and keyword scanners, the encoder rejections, and the
// protocol failures a scripted or stubbed connection produces. It never weakens
// an existing test; every case pins one branch and its observable result.

// copyCovSocket is a net.Conn stub for tests that drive a conn without a peer.
type copyCovSocket struct {
	mu       sync.Mutex
	closed   bool
	canceled chan struct{}
	once     sync.Once
}

func (s *copyCovSocket) Read([]byte) (int, error)    { return 0, io.EOF }
func (s *copyCovSocket) Write(p []byte) (int, error) { return len(p), nil }
func (s *copyCovSocket) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
func (s *copyCovSocket) LocalAddr() net.Addr  { return copyCovAddr{} }
func (s *copyCovSocket) RemoteAddr() net.Addr { return copyCovAddr{} }

// SetDeadline signals the cancellation deadline startCancel installs, so a test
// can wait for the watcher instead of sleeping.
func (s *copyCovSocket) SetDeadline(deadline time.Time) error {
	if deadline.Equal(time.Unix(1, 0)) && s.canceled != nil {
		s.once.Do(func() { close(s.canceled) })
	}
	return nil
}

func (s *copyCovSocket) SetReadDeadline(time.Time) error  { return nil }
func (s *copyCovSocket) SetWriteDeadline(time.Time) error { return nil }

type copyCovAddr struct{}

func (copyCovAddr) Network() string { return "copycov" }
func (copyCovAddr) String() string  { return "copycov" }

// copyCovSink is a wire sink that can fail and can run a hook on every write.
// The hook lets a test end a copy stream's completion wait at the exact write
// that aborts it, instead of blocking on a peer that will never answer.
type copyCovSink struct {
	mu      sync.Mutex
	data    bytes.Buffer
	err     error
	onWrite func()
}

func (s *copyCovSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onWrite != nil {
		s.onWrite()
	}
	if s.err != nil {
		return 0, s.err
	}
	return s.data.Write(p)
}

// copyCovDoneSink closes done on its first write and then fails with err.
func copyCovDoneSink(done chan struct{}, err error) *copyCovSink {
	var once sync.Once
	return &copyCovSink{err: err, onWrite: func() { once.Do(func() { close(done) }) }}
}

// copyCovFrame frames one backend message.
func copyCovFrame(typ wire.MsgType, payload []byte) []byte {
	frame := make([]byte, 5+len(payload))
	frame[0] = byte(typ)
	binary.BigEndian.PutUint32(frame[1:], uint32(4+len(payload)))
	copy(frame[5:], payload)
	return frame
}

// copyCovScript concatenates framed messages into one readable response.
func copyCovScript(frames ...[]byte) []byte {
	var script []byte
	for _, frame := range frames {
		script = append(script, frame...)
	}
	return script
}

func copyCovErrorFrame(code, message string) []byte {
	return copyCovFrame(wire.MsgErrorResponse, wire.EncodeErrorResponse(
		wire.ErrorField{Code: wire.ErrorSeverity, Value: "ERROR"},
		wire.ErrorField{Code: wire.ErrorCode, Value: code},
		wire.ErrorField{Code: wire.ErrorMessage, Value: message},
	))
}

func copyCovReadyFrame(status byte) []byte {
	return copyCovFrame(wire.MsgReadyForQuery, []byte{status})
}

func copyCovCopyInFrame(format int8) []byte {
	return copyCovFrame(wire.MsgCopyInResponse, wire.EncodeCopyInResponse(format, []int16{0}))
}

// copyCovNoticeFrame is the legal asynchronous message a server may send while
// a command is in flight.
func copyCovNoticeFrame() []byte {
	return copyCovFrame(wire.MsgNoticeResponse, wire.EncodeNoticeResponse(
		wire.ErrorField{Code: wire.ErrorSeverity, Value: "NOTICE"},
		wire.ErrorField{Code: wire.ErrorMessage, Value: "notice"},
	))
}

// copyCovNewConn builds a conn whose reader replays script and whose socket and
// writer are test doubles.
func copyCovNewConn(script []byte, sink io.Writer) *conn {
	socket := &copyCovSocket{canceled: make(chan struct{})}
	if sink == nil {
		sink = io.Discard
	}
	c := &conn{
		netConn: socket,
		reader:  wire.NewReader(bytes.NewReader(script), 0),
		writer:  wire.NewWriter(sink),
		cfg:     &Config{},
		params:  map[string]string{},
	}
	return c
}

// TestCopyCovKindString names every storage kind, so a column error always says
// which type rejected the value.
func TestCopyCovKindString(t *testing.T) {
	for _, tc := range []struct {
		kind copyKind
		want string
	}{
		{copyInt2, "smallint"},
		{copyInt4, "integer"},
		{copyInt8, "bigint"},
		{copyFloat4, "real"},
		{copyFloat8, "double precision"},
		{copyBool, "boolean"},
		{copyText, "text"},
		{copyBytea, "bytea"},
		{copyDateDays, "date"},
		{copyTimestamp, "timestamp"},
		{copyTimestamptz, "timestamp with time zone"},
		{copyTime, "time"},
		{copyUUID, "uuid"},
		{copyJSON, "json"},
		{copyJSONB, "jsonb"},
		{copyInt1, "tinyint"},
		{copyUint1, "unsigned tinyint"},
		{copyUint4, "unsigned integer"},
		{copyUint8, "unsigned bigint"},
		{copyZonedTimestamp, "timestamp"},
		{copyTimeTicks, "time"},
		{0, "unknown"},
		{copyKind(255), "unknown"},
	} {
		if got := tc.kind.String(); got != tc.want {
			t.Errorf("copyKind(%d).String() = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

// TestCopyCovSQLKeywordsBranches proves the keyword scanner skips line and block
// comments and dollar-quoted text, including a lone '$' that opens no quote.
func TestCopyCovSQLKeywordsBranches(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"COPY t -- note\n FROM STDIN", []string{"copy", "t", "from", "stdin"}},
		{"COPY t -- note", []string{"copy", "t"}},
		{"COPY t /* note */ FROM STDIN", []string{"copy", "t", "from", "stdin"}},
		{"COPY t FROM STDIN WITH NULL $$x$$", []string{"copy", "t", "from", "stdin", "with", "null"}},
		{"COPY t FROM STDIN WITH NULL $x", []string{"copy", "t", "from", "stdin", "with", "null", "x"}},
	} {
		if got := sqlKeywords(tc.query); strings.Join(got, " ") != strings.Join(tc.want, " ") {
			t.Errorf("sqlKeywords(%q) = %v, want %v", tc.query, got, tc.want)
		}
	}
	if from, to := copyDirection("COPY t -- note\n FROM STDIN"); !from || to {
		t.Errorf("copyDirection through a comment = %t, %t, want FROM STDIN", from, to)
	}
	if from, to := copyDirection("COPY t CSV"); from || to {
		t.Errorf("copyDirection without a direction keyword = %t, %t, want none", from, to)
	}
}

// TestCopyCovWalkSQLWordsBranches proves the word walker skips the same trivia
// as sqlKeywords, since the option scan starts from its answer.
func TestCopyCovWalkSQLWordsBranches(t *testing.T) {
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"COPY t -- note\n FROM STDIN", "copy t from stdin"},
		{"COPY t -- note", "copy t"},
		{"COPY t FROM STDIN WITH NULL $$x$$", "copy t from stdin with null"},
		{"COPY t FROM STDIN WITH NULL $x", "copy t from stdin with null x"},
	} {
		var words []string
		walkSQLWords(tc.query, func(word string, end int) {
			if end <= 0 || end > len(tc.query) {
				t.Errorf("walkSQLWords(%q) reported end %d", tc.query, end)
			}
			words = append(words, word)
		})
		if got := strings.Join(words, " "); got != tc.want {
			t.Errorf("walkSQLWords(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

// TestCopyCovFormatOptionBranches covers the scanner paths of the format
// reader: no source clause, comments, E-strings, dollar quotes, the legacy bare
// formats and the rejected spellings.
func TestCopyCovFormatOptionBranches(t *testing.T) {
	for _, tc := range []struct {
		query    string
		format   copyFormat
		explicit bool
		wantErr  bool
	}{
		{"COPY t", copyFormatText, false, false},
		{"COPY t FROM STDIN -- note\n WITH (FORMAT csv)", copyFormatCSV, true, false},
		{"COPY t FROM STDIN /* note */ WITH (FORMAT binary)", copyFormatBinary, true, false},
		{"COPY t FROM STDIN WITH (FORMAT E'csv')", copyFormatCSV, true, false},
		{"COPY t FROM STDIN WITH (NULL $$x$$)", copyFormatText, false, false},
		{"COPY t FROM STDIN WITH (NULL $x)", copyFormatText, false, false},
		{"COPY t FROM STDIN CSV", copyFormatCSV, true, false},
		{"COPY t FROM STDIN BINARY", copyFormatBinary, true, false},
		{"COPY t FROM STDIN TEXT", copyFormatText, true, false},
		{"COPY t FROM STDIN WITH (FORMAT)", copyFormatText, false, true},
		{"COPY t FROM STDIN WITH (FORMAT xml)", copyFormatText, false, true},
		{"COPY t FROM STDIN -- note", copyFormatText, false, false},
		{"COPY t FROM STDIN WHERE label = csv", copyFormatText, false, false},
	} {
		format, explicit, err := copyFormatOption(tc.query)
		if (err != nil) != tc.wantErr {
			t.Errorf("copyFormatOption(%q) error = %v, want error %t", tc.query, err, tc.wantErr)
			continue
		}
		if format != tc.format || explicit != tc.explicit {
			t.Errorf("copyFormatOption(%q) = %v, %t, want %v, %t",
				tc.query, format, explicit, tc.format, tc.explicit)
		}
	}
}

type copyCovPair struct{ option, value string }

// copyCovPairs walks an option clause and reports every pair it yields.
func copyCovPairs(clause string) []copyCovPair {
	var pairs []copyCovPair
	walkCopyOptions(clause, func(option, value string) bool {
		pairs = append(pairs, copyCovPair{option, value})
		return true
	})
	return pairs
}

// copyCovPairsUntil walks an option clause until stop returns true and reports
// whether the walk ran to its end.
func copyCovPairsUntil(clause string, stop func(option, value string) bool) ([]copyCovPair, bool) {
	var pairs []copyCovPair
	completed := true
	walkCopyOptions(clause, func(option, value string) bool {
		pairs = append(pairs, copyCovPair{option, value})
		if stop(option, value) {
			completed = false
			return false
		}
		return true
	})
	return pairs, completed
}

// TestCopyCovWalkCopyOptionsBranches covers the option walker paths: comments,
// a value with no option name, dollar-quoted values, a lone '$' and every way
// the visitor stops the walk.
func TestCopyCovWalkCopyOptionsBranches(t *testing.T) {
	for _, tc := range []struct {
		clause string
		want   []copyCovPair
	}{
		{"-- note\nWITH (FORMAT csv)", []copyCovPair{{"format", "csv"}}},
		{"WITH (NULL 'x') -- trailing", []copyCovPair{{"null", "x"}}},
		{"/* note */ WITH (NULL 'x')", []copyCovPair{{"null", "x"}}},
		{"('x')", nil},
		{"WITH (NULL $$x$$)", []copyCovPair{{"null", "true"}}},
		{"WITH (NULL $)", []copyCovPair{{"null", "true"}}},
		{"WITH (HEADER 1)", []copyCovPair{{"header", "1"}}},
	} {
		got := copyCovPairs(tc.clause)
		if len(got) != len(tc.want) {
			t.Errorf("walkCopyOptions(%q) = %v, want %v", tc.clause, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("walkCopyOptions(%q)[%d] = %v, want %v", tc.clause, i, got[i], tc.want[i])
			}
		}
	}
	for _, tc := range []struct {
		name   string
		clause string
		stop   func(option, value string) bool
	}{
		{"separator flush", "WITH (ENCODING, FORMAT csv)", func(o, _ string) bool { return o == "encoding" }},
		{"numeric value", "WITH (ENCODING 0)", func(o, v string) bool { return o == "encoding" && v == "0" }},
		{"valueless option", "WITH (ENCODING NULL 'x')", func(o, _ string) bool { return o == "encoding" }},
	} {
		if pairs, completed := copyCovPairsUntil(tc.clause, tc.stop); completed {
			t.Errorf("%s: walkCopyOptions(%q) ran past the visitor's stop", tc.name, tc.clause)
		} else if len(pairs) == 0 {
			t.Errorf("%s: walkCopyOptions(%q) reported no pair", tc.name, tc.clause)
		}
	}
}

// TestCopyCovTextFramingOptionBranches covers the framing reader paths the
// option walker feeds: no source, an empty value, comments, a quoted identifier
// and each rejected option shape.
func TestCopyCovTextFramingOptionBranches(t *testing.T) {
	for _, tc := range []struct {
		query     string
		delimiter byte
		null      string
		wantErr   bool
	}{
		{"COPY t", '\t', `\N`, false},
		{"COPY t FROM STDIN WITH (FORMAT '')", '\t', `\N`, false},
		{"COPY t FROM STDIN WITH (NULL '')", '\t', `\N`, true},
		{`COPY t FROM STDIN WITH (NULL 'O''Brien')`, '\t', "O'Brien", false},
		{`COPY t FROM STDIN WITH (NULL E'\116')`, '\t', "N", false},
		{`COPY t FROM STDIN WITH (NULL E'\v')`, '\t', "\v", false},
		{`COPY t FROM STDIN WITH (NULL E'\x4e')`, '\t', "N", false},
		{`COPY t FROM STDIN WITH (NULL 'a|', DELIMITER '|')`, '\t', `\N`, true},
		{`COPY t FROM STDIN WITH (NULL E'a\n')`, '\t', `\N`, true},
		{`COPY t FROM STDIN WITH (NULL "a""b")`, '\t', `a"b`, false},
		{"COPY t FROM STDIN WITH (FORMAT csv) -- trailing", '\t', `\N`, false},
		{"COPY t FROM STDIN -- note\n WITH (DELIMITER '|')", '|', `\N`, false},
		{"COPY t FROM STDIN WITH (ENCODING, FORMAT csv)", '\t', `\N`, true},
		{"COPY t FROM STDIN WITH (ENCODING 0)", '\t', `\N`, true},
		{"COPY t FROM STDIN WITH (ENCODING NULL 'x')", '\t', `\N`, true},
		{`COPY t FROM STDIN WHERE header = 'x'`, '\t', `\N`, false},
	} {
		framing, err := copyTextFramingOption(tc.query)
		if (err != nil) != tc.wantErr {
			t.Errorf("copyTextFramingOption(%q) error = %v, want error %t", tc.query, err, tc.wantErr)
			continue
		}
		if err != nil {
			continue
		}
		if framing.delimiter != tc.delimiter || framing.null != tc.null {
			t.Errorf("copyTextFramingOption(%q) = %+v, want delimiter %q and null %q",
				tc.query, framing, tc.delimiter, tc.null)
		}
	}
}

// TestCopyCovFramingApplyDirect pins the two framing rejections the option
// walker cannot express as a query: a backslash delimiter and an empty marker.
func TestCopyCovFramingApplyDirect(t *testing.T) {
	framing := defaultCopyFraming
	if err := framing.apply("delimiter", `\`); err == nil {
		t.Error("apply accepted a backslash DELIMITER")
	}
	if err := framing.apply("null", ""); err == nil {
		t.Error("apply accepted an empty NULL marker")
	}
	if err := framing.apply("on_error", "ignore"); err != nil {
		t.Errorf("apply(on_error) = %v, want it ignored", err)
	}
}

// TestCopyCovUnescapeOption covers the escape table and the trailing-backslash
// rejection of an E-string option value.
func TestCopyCovUnescapeOption(t *testing.T) {
	if _, err := unescapeCopyOption(`abc\`); err == nil {
		t.Error("unescapeCopyOption accepted a trailing backslash")
	}
	got, err := unescapeCopyOption(`a\r\t\b\f\vz`)
	if err != nil {
		t.Fatalf("unescapeCopyOption: %v", err)
	}
	if want := "a\r\t\b\f\vz"; got != want {
		t.Errorf("unescapeCopyOption = %q, want %q", got, want)
	}
	got, err = unescapeCopyOption(`\101\x42\u0043\U00000044`)
	if err != nil {
		t.Fatalf("unescapeCopyOption numeric escapes: %v", err)
	}
	if want := "ABCD"; got != want {
		t.Errorf("unescapeCopyOption numeric escapes = %q, want %q", got, want)
	}
}

// TestCopyCovUnescapeOptionErrorsAndHexDigits covers the malformed escape
// paths and the upper/lower-case hex digit branches of an E-string option.
func TestCopyCovUnescapeOptionErrorsAndHexDigits(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    string
		wantErr string
	}{
		{"invalid hexadecimal escape", `\x`, "", "invalid hexadecimal escape"},
		{"invalid hexadecimal digit", `\xG`, "", "invalid hexadecimal escape"},
		{"short unicode escape", `\u12`, "", "short unicode escape"},
		{"invalid unicode digit", `\u12ZZ`, "", "invalid unicode escape"},
		{"invalid unicode code point", `\U00110000`, "", "invalid unicode code point"},
		{"unknown escape kept", `\q`, "q", ""},
		{"uppercase hex", `\x4E`, "N", ""},
		{"lowercase hex", `\x4e`, "N", ""},
		{"hex stops at non-digit", `\x4Z`, "\x04Z", ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := unescapeCopyOption(testCase.value)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("unescapeCopyOption(%q) error = %v, want %q", testCase.value, err, testCase.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unescapeCopyOption(%q): %v", testCase.value, err)
			}
			if got != testCase.want {
				t.Fatalf("unescapeCopyOption(%q) = %q, want %q", testCase.value, got, testCase.want)
			}
		})
	}
}

// TestCopyCovOptionValueErrors covers the unterminated and malformed quoted
// option values reached through the FORMAT reader.
func TestCopyCovOptionValueErrors(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		query string
		want  string
	}{
		{"unterminated string option", "COPY t FROM STDIN WITH (FORMAT 'csv)", "unterminated COPY option value"},
		{"unterminated E-string option", "COPY t FROM STDIN WITH (FORMAT E'csv)", "unterminated COPY option value"},
		{"invalid E-string escape", `COPY t FROM STDIN WITH (FORMAT E'\xZZ')`, "invalid hexadecimal escape"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if _, _, err := copyFormatOption(testCase.query); err == nil ||
				!strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("copyFormatOption(%q) error = %v, want %q", testCase.query, err, testCase.want)
			}
		})
	}
}

// TestCopyCovFramingValidateEmptyNull covers the direct validate guard for a
// marker the row framing cannot represent.
func TestCopyCovFramingValidateEmptyNull(t *testing.T) {
	framing := defaultCopyFraming
	framing.null = ""
	if err := framing.validate(); err == nil || !strings.Contains(err.Error(), "empty value") {
		t.Fatalf("validate with an empty NULL marker = %v, want an empty-value rejection", err)
	}
}

// TestCopyCovRejectMultiStatementMalformed covers the lexical-error path of the
// multi-statement COPY guard before any bytes are sent.
func TestCopyCovRejectMultiStatementMalformed(t *testing.T) {
	profile, _ := ModePG.profile()
	if err := rejectMultiStatementCopy("COPY t FROM STDIN; SELECT 'unterminated", profile); err == nil {
		t.Fatal("rejectMultiStatementCopy accepted a malformed batch")
	}
}

// TestCopyCovCopyOutRowsNextArgumentCount pins the chunk-stream contract: one
// column, and a drained stream answers io.EOF.
func TestCopyCovCopyOutRowsNextArgumentCount(t *testing.T) {
	if err := (&copyOutRows{}).Next(nil); err == nil {
		t.Error("Next with no destination succeeded")
	}
	if err := (&copyOutRows{ready: true}).Next(make([]driver.Value, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("Next on a drained stream = %v, want io.EOF", err)
	}
}

// TestCopyCovCopyOutRowsNextFailures covers every failure Next reports: a read
// error, an asynchronous message error, a malformed ReadyForQuery, a server
// error whose drain also fails, and an unexpected message.
func TestCopyCovCopyOutRowsNextFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script []byte
		want   string
	}{
		{"read error", nil, "read COPY data"},
		{"asynchronous error", copyCovScript(copyCovFrame(wire.MsgParameterStatus, []byte("no-nul"))), "ParameterStatus"},
		{"malformed ready status", copyCovScript(copyCovFrame(wire.MsgReadyForQuery, nil)), "ReadyForQuery"},
		{"server error then read failure", copyCovScript(copyCovErrorFrame("57014", "aborted")), "drain response"},
		{"unexpected message", copyCovScript(copyCovFrame(wire.MsgDataRow, nil)), "unexpected message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := copyCovNewConn(tc.script, nil)
			r := &copyOutRows{conn: c}
			err := r.Next(make([]driver.Value, 1))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Next error = %v, want one containing %q", err, tc.want)
			}
			if c.netConn != nil {
				t.Error("a failed chunk stream left the connection reusable")
			}
		})
	}
	// A notice between chunks is asynchronous, not a failure.
	noticed := copyCovNewConn(copyCovScript(
		copyCovNoticeFrame(),
		copyCovFrame(wire.MsgCopyData, wire.EncodeCopyData([]byte("1\n"))),
	), nil)
	dest := make([]driver.Value, 1)
	if err := (&copyOutRows{conn: noticed}).Next(dest); err != nil {
		t.Fatalf("Next after a notice: %v", err)
	}
	if chunk, ok := dest[0].([]byte); !ok || string(chunk) != "1\n" {
		t.Errorf("Next after a notice = %v, want the 1\\n chunk", dest[0])
	}
}

// TestCopyCovCopyOutRowsCloseFailures covers every failure Close reports while
// draining an abandoned stream.
func TestCopyCovCopyOutRowsCloseFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script []byte
		want   string
	}{
		{"read error", nil, "drain COPY stream"},
		{"asynchronous error", copyCovScript(copyCovFrame(wire.MsgParameterStatus, []byte("no-nul"))), "ParameterStatus"},
		{"server error", copyCovScript(copyCovErrorFrame("57014", "aborted"), copyCovReadyFrame(wire.StatusIdle)), "aborted"},
		{"malformed ready status", copyCovScript(copyCovFrame(wire.MsgReadyForQuery, nil)), "ReadyForQuery"},
		{"unexpected message", copyCovScript(copyCovFrame(wire.MsgDataRow, nil)), "unexpected message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := copyCovNewConn(tc.script, nil)
			r := &copyOutRows{conn: c}
			err := r.Close()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Close error = %v, want one containing %q", err, tc.want)
			}
		})
	}
	// A notice while draining is asynchronous, not a failure.
	noticed := copyCovNewConn(copyCovScript(copyCovNoticeFrame(), copyCovReadyFrame(wire.StatusIdle)), nil)
	if err := (&copyOutRows{conn: noticed}).Close(); err != nil {
		t.Fatalf("Close after a notice: %v", err)
	}
}

// TestCopyCovQueryCopyOutFailures covers the response failures of the COPY TO
// STDOUT start: a closed connection, a send failure, a read failure, an
// asynchronous error, a malformed response, a server error, a failed drain after
// an empty completion and an unexpected message.
func TestCopyCovQueryCopyOutFailures(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{}).queryCopyOut(ctx, "COPY t TO STDOUT"); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("queryCopyOut on a closed connection = %v, want %v", err, driver.ErrBadConn)
	}
	writeErr := &copyCovSink{err: errors.New("write boom")}
	writeConn := copyCovNewConn(nil, writeErr)
	if _, err := writeConn.queryCopyOut(ctx, "COPY t TO STDOUT"); err == nil || !strings.Contains(err.Error(), "send query") {
		t.Errorf("queryCopyOut with a failing writer = %v, want a send error", err)
	}
	for _, tc := range []struct {
		name   string
		script []byte
		want   string
	}{
		{"read error", nil, "read COPY response"},
		{"asynchronous error", copyCovScript(copyCovFrame(wire.MsgParameterStatus, []byte("no-nul"))), "ParameterStatus"},
		{"malformed response", copyCovScript(copyCovFrame(wire.MsgCopyOutResponse, []byte{0})), "malformed CopyOutResponse"},
		{"server error", copyCovScript(copyCovErrorFrame("57014", "aborted"), copyCovReadyFrame(wire.StatusIdle)), "aborted"},
		{"failed drain after completion", copyCovScript(copyCovFrame(wire.MsgCommandComplete, wire.EncodeCommandComplete("COPY 0"))), "drain response"},
		{"server-side copy without data", copyCovScript(
			copyCovFrame(wire.MsgCommandComplete, wire.EncodeCommandComplete("COPY 5")),
			copyCovReadyFrame(wire.StatusIdle)), "without returning data"},
		{"unexpected message", copyCovScript(copyCovFrame(wire.MsgDataRow, nil)), "unexpected message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := copyCovNewConn(tc.script, nil)
			if _, err := c.queryCopyOut(ctx, "COPY t TO STDOUT"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("queryCopyOut error = %v, want one containing %q", err, tc.want)
			}
		})
	}
	// A notice before the copy response is asynchronous, not a failure.
	noticed := copyCovNewConn(copyCovScript(
		copyCovNoticeFrame(),
		copyCovFrame(wire.MsgCopyOutResponse, wire.EncodeCopyInResponse(0, nil)),
		copyCovReadyFrame(wire.StatusIdle),
	), nil)
	stream, err := noticed.queryCopyOut(ctx, "COPY t TO STDOUT")
	if err != nil {
		t.Fatalf("queryCopyOut after a notice: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close of the noticed stream: %v", err)
	}
}

// TestCopyCovPrepareCopyInGuards covers the pre-send refusals of a COPY stream:
// notice reentry, a failed transaction, a second stream, a cancelled context, an
// unsupported format, an unrepresentable framing option, a closed connection and
// a failed send.
func TestCopyCovPrepareCopyInGuards(t *testing.T) {
	ctx := context.Background()
	noticing := &conn{txStatus: wire.StatusInTransaction}
	noticing.inNotice.Store(1)
	if _, err := noticing.prepareCopyIn(ctx, CopyIn("t", "a")); !errors.Is(err, errNoticeReentry) {
		t.Errorf("prepareCopyIn during a notice = %v, want %v", err, errNoticeReentry)
	}
	failed := &conn{txStatus: wire.StatusFailedTransaction}
	if _, err := failed.prepareCopyIn(ctx, CopyIn("t", "a")); !errors.Is(err, errCopyFailedTx) {
		t.Errorf("prepareCopyIn in a failed transaction = %v, want %v", err, errCopyFailedTx)
	}
	busy := &conn{txStatus: wire.StatusInTransaction}
	busy.setActiveCopy(&copyIn{})
	if _, err := busy.prepareCopyIn(ctx, CopyIn("t", "a")); !errors.Is(err, errCopyInProgress) {
		t.Errorf("prepareCopyIn with an open stream = %v, want %v", err, errCopyInProgress)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	ready := &conn{txStatus: wire.StatusInTransaction}
	if _, err := ready.prepareCopyIn(cancelled, CopyIn("t", "a")); !errors.Is(err, context.Canceled) {
		t.Errorf("prepareCopyIn with a cancelled context = %v, want context.Canceled", err)
	}
	if _, err := ready.prepareCopyIn(ctx, `COPY t (a) FROM STDIN WITH (FORMAT xml)`); err == nil ||
		!strings.Contains(err.Error(), "unsupported COPY format") {
		t.Errorf("prepareCopyIn with an unsupported format = %v, want a format rejection", err)
	}
	if _, err := ready.prepareCopyIn(ctx, `COPY t (a) FROM STDIN WITH (DELIMITER 'ab')`); err == nil ||
		!strings.Contains(err.Error(), "single character") {
		t.Errorf("prepareCopyIn with an unrepresentable delimiter = %v, want a delimiter rejection", err)
	}
	closed := &conn{txStatus: wire.StatusInTransaction}
	if _, err := closed.prepareCopyIn(ctx, CopyIn("t", "a")); !errors.Is(err, driver.ErrBadConn) {
		t.Errorf("prepareCopyIn on a closed connection = %v, want %v", err, driver.ErrBadConn)
	}
	if _, err := ready.prepareCopyIn(ctx, `COPY t FROM '/tmp/in.csv'`); !errors.Is(err, errCopySourceUnsupported) {
		t.Errorf("prepareCopyIn of a server-side source = %v, want %v", err, errCopySourceUnsupported)
	}
	sendConn := copyCovNewConn(nil, &copyCovSink{err: errors.New("write boom")})
	sendConn.txStatus = wire.StatusInTransaction
	if _, err := sendConn.prepareCopyIn(ctx, CopyIn("t", "a")); err == nil || !strings.Contains(err.Error(), "send COPY") {
		t.Errorf("prepareCopyIn with a failing writer = %v, want a send error", err)
	}
}

// TestCopyCovAwaitCopyInResponseErrors covers every response the handshake
// refuses: an asynchronous error, a malformed response, a COPY TO stream, a
// server error and an unexpected message.
func TestCopyCovAwaitCopyInResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		script  []byte
		want    string
		wantErr error
		retired bool
	}{
		{"read error", nil, "read COPY response", nil, true},
		{"asynchronous error", copyCovScript(copyCovFrame(wire.MsgParameterStatus, []byte("no-nul"))), "ParameterStatus", nil, true},
		{"malformed response", copyCovScript(copyCovFrame(wire.MsgCopyInResponse, []byte{0})), "malformed CopyInResponse", nil, true},
		{"copy out response", copyCovScript(copyCovFrame(wire.MsgCopyOutResponse, wire.EncodeCopyInResponse(0, nil))), "", errCopyOutNotSupported, true},
		{"server error", copyCovScript(copyCovErrorFrame("57014", "aborted"), copyCovReadyFrame(wire.StatusIdle)), "aborted", nil, false},
		{"unexpected message", copyCovScript(copyCovFrame(wire.MsgDataRow, nil)), "unexpected message", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := copyCovNewConn(tc.script, nil)
			c.txStatus = wire.StatusInTransaction
			_, err := c.prepareCopyIn(context.Background(), CopyIn("t", "a"))
			if err == nil {
				t.Fatal("prepareCopyIn accepted a refused response")
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("prepareCopyIn error = %v, want %v", err, tc.wantErr)
				}
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("prepareCopyIn error = %v, want one containing %q", err, tc.want)
			}
			if retired := c.netConn == nil; retired != tc.retired {
				t.Errorf("connection retired = %t, want %t", retired, tc.retired)
			}
		})
	}
	// A notice before the copy response is consumed, not refused.
	noticed := copyCovNewConn(copyCovScript(copyCovNoticeFrame(), copyCovCopyInFrame(0)), nil)
	noticed.txStatus = wire.StatusInTransaction
	prepared, err := noticed.prepareCopyIn(context.Background(), CopyIn("t", "a"))
	if err != nil {
		t.Fatalf("prepareCopyIn after a notice: %v", err)
	}
	_ = prepared.Close()
}

// TestCopyCovReadResultFailures covers the completion reader: an asynchronous
// error, a malformed completion tag, a malformed ReadyForQuery and an
// unexpected message all retire the connection and surface on the next Exec.
func TestCopyCovReadResultFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  []byte
		want string
	}{
		{"asynchronous error", copyCovFrame(wire.MsgParameterStatus, []byte("no-nul")), "ParameterStatus"},
		{"malformed completion tag", copyCovFrame(wire.MsgCommandComplete, []byte("COPY")), "malformed CommandComplete"},
		{"malformed ready status", copyCovFrame(wire.MsgReadyForQuery, nil), "malformed ReadyForQuery"},
		{"unknown ready status", copyCovScript(
			copyCovFrame(wire.MsgCommandComplete, []byte("COPY 0\x00")),
			copyCovFrame(wire.MsgReadyForQuery, []byte{'X'}),
		), "malformed ReadyForQuery status"},
		{"missing completion tag", copyCovScript(copyCovNoticeFrame(), copyCovReadyFrame(wire.StatusInTransaction)), "without a completion tag"},
		{"unexpected message", copyCovFrame(wire.MsgDataRow, nil), "unexpected message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := copyCovNewConn(copyCovScript(copyCovCopyInFrame(0), tc.bad), nil)
			c.txStatus = wire.StatusInTransaction
			prepared, err := c.prepareCopyIn(context.Background(), CopyIn("t", "a"))
			if err != nil {
				t.Fatalf("prepareCopyIn: %v", err)
			}
			ci := prepared.(*copyIn)
			_, err = ci.Exec(nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("finish Exec error = %v, want one containing %q", err, tc.want)
			}
			var uncertainErr *UncertainError
			if !errors.As(err, &uncertainErr) {
				t.Errorf("completion failure = %v, want *UncertainError", err)
			}
			if c.netConn != nil {
				t.Error("a failed completion left the connection reusable")
			}
		})
	}
}

// copyCovCancelReader delivers one scripted response and cancels the caller's
// context from inside the read, waiting until the cancellation watcher has run.
type copyCovCancelReader struct {
	payload []byte
	cancel  context.CancelFunc
	watched <-chan struct{}
	read    bool
}

func (r *copyCovCancelReader) Read(p []byte) (int, error) {
	if r.read {
		return 0, io.EOF
	}
	r.read = true
	n := copy(p, r.payload)
	r.cancel()
	select {
	case <-r.watched:
	case <-time.After(2 * time.Second):
	}
	return n, nil
}

// TestCopyCovPrepareCopyInCanceledHandshake proves a cancellation that lands as
// the server enters copy mode is reported as an uncertain start, because the
// statement reached the server but the stream never began.
func TestCopyCovPrepareCopyInCanceledHandshake(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	socket := &copyCovSocket{canceled: make(chan struct{})}
	c := &conn{
		netConn: socket,
		reader: wire.NewReader(&copyCovCancelReader{
			payload: copyCovCopyInFrame(0),
			cancel:  cancel,
			watched: socket.canceled,
		}, 0),
		writer:   wire.NewWriter(io.Discard),
		cfg:      &Config{},
		params:   map[string]string{},
		txStatus: wire.StatusInTransaction,
	}
	_, err := c.prepareCopyIn(ctx, CopyIn("t", "a"))
	if err == nil || !strings.Contains(err.Error(), "canceled while starting COPY") {
		t.Fatalf("prepareCopyIn with a cancel during the handshake = %v, want the cancellation error", err)
	}
	if c.netConn != nil {
		t.Error("a canceled COPY handshake left the connection reusable")
	}
}

// TestCopyCovExecContextGuards covers the row-path refusals: notice reentry, a
// closed statement, a retired connection, a cancelled context, a stream the
// server already ended, a recorded stream error, named parameters, an oversized
// row and a failed flush.
func TestCopyCovExecContextGuards(t *testing.T) {
	ctx := context.Background()
	noticing := &conn{}
	noticing.inNotice.Store(1)
	if _, err := (&copyIn{conn: noticing}).ExecContext(ctx, nil); !errors.Is(err, errNoticeReentry) {
		t.Errorf("ExecContext during a notice = %v, want %v", err, errNoticeReentry)
	}
	if _, err := (&copyIn{conn: &conn{}, closed: true}).ExecContext(ctx, nil); !errors.Is(err, errCopyInClosed) {
		t.Errorf("ExecContext on a closed statement = %v, want %v", err, errCopyInClosed)
	}
	_, brokenErr := (&copyIn{conn: &conn{}, bad: true}).ExecContext(ctx, nil)
	var brokenUncertain *UncertainError
	if !errors.As(brokenErr, &brokenUncertain) || !errors.Is(brokenErr, errCopyInBroken) {
		t.Errorf("ExecContext on a failed COPY stream = %v, want an *UncertainError wrapping %v", brokenErr, errCopyInBroken)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := (&copyIn{conn: &conn{}}).ExecContext(cancelled, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("ExecContext with a cancelled context = %v, want context.Canceled", err)
	}
	boom := errors.New("stream failed")
	ended := make(chan struct{})
	close(ended)
	if _, err := (&copyIn{conn: &conn{}, done: ended, err: boom}).ExecContext(ctx, nil); !errors.Is(err, boom) {
		t.Errorf("ExecContext after a failed stream = %v, want %v", err, boom)
	}
	empty := make(chan struct{})
	close(empty)
	if _, err := (&copyIn{conn: &conn{}, done: empty}).ExecContext(ctx, nil); !errors.Is(err, errCopyInClosed) {
		t.Errorf("ExecContext after the server ended the stream = %v, want %v", err, errCopyInClosed)
	}
	// A stream error recorded before the completion reader closes done must be
	// waited for, not reported as a write race.
	late := make(chan struct{})
	lateStream := &copyIn{conn: &conn{}, done: late, err: boom}
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(late)
	}()
	if _, err := lateStream.ExecContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: "1"}}); !errors.Is(err, boom) {
		t.Errorf("ExecContext with a pending completion = %v, want %v", err, boom)
	}
	// Named parameters are refused after the row framing started.
	namedDone := make(chan struct{})
	namedConn := copyCovNewConn(nil, copyCovDoneSink(namedDone, nil))
	named := &copyIn{conn: namedConn, done: namedDone, framing: defaultCopyFraming}
	if _, err := named.ExecContext(ctx, []driver.NamedValue{{Name: "x", Ordinal: 1, Value: "1"}}); err == nil ||
		!strings.Contains(err.Error(), "named parameters") {
		t.Errorf("ExecContext with a named parameter = %v, want a named-parameter rejection", err)
	}
	// A row that would exceed the message bound is refused before it is sent.
	oversizeDone := make(chan struct{})
	oversizeConn := copyCovNewConn(nil, copyCovDoneSink(oversizeDone, nil))
	oversize := &copyIn{
		conn:    oversizeConn,
		done:    oversizeDone,
		framing: defaultCopyFraming,
		buffer:  make([]byte, wire.MaxMessageSize, wire.MaxMessageSize+64),
	}
	if _, err := oversize.ExecContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: "1"}}); err == nil ||
		!strings.Contains(err.Error(), "maximum message size") {
		t.Errorf("ExecContext with an oversized row = %v, want a size rejection", err)
	}
	// A failed flush is reported instead of dropping the buffered rows.
	flushDone := make(chan struct{})
	flushConn := copyCovNewConn(nil, copyCovDoneSink(flushDone, errors.New("write boom")))
	flush := &copyIn{
		conn:    flushConn,
		done:    flushDone,
		framing: defaultCopyFraming,
		buffer:  make([]byte, copyBufferSize, copyBufferSize+64),
	}
	if _, err := flush.ExecContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: "1"}}); err == nil {
		t.Error("ExecContext accepted a failed flush")
	}
}

// TestCopyCovExecRawGuards covers the raw-chunk refusals: a named parameter, a
// byte payload, an oversized chunk and a failed flush.
func TestCopyCovExecRawGuards(t *testing.T) {
	namedDone := make(chan struct{})
	namedConn := copyCovNewConn(nil, copyCovDoneSink(namedDone, nil))
	named := &copyIn{conn: namedConn, done: namedDone}
	if _, err := named.execRaw([]driver.NamedValue{{Name: "x", Ordinal: 1, Value: "a"}}); err == nil ||
		!strings.Contains(err.Error(), "named parameters") {
		t.Errorf("execRaw with a named parameter = %v, want a named-parameter rejection", err)
	}
	bytesDone := make(chan struct{})
	bytesConn := copyCovNewConn(nil, copyCovDoneSink(bytesDone, nil))
	bytesStream := &copyIn{conn: bytesConn, done: bytesDone}
	result, err := bytesStream.execRaw([]driver.NamedValue{{Ordinal: 1, Value: []byte("1\ta\n")}})
	if err != nil {
		t.Fatalf("execRaw with a byte payload: %v", err)
	}
	if result == nil {
		t.Fatal("execRaw with a byte payload returned no result")
	}
	oversizeDone := make(chan struct{})
	oversizeConn := copyCovNewConn(nil, copyCovDoneSink(oversizeDone, nil))
	oversize := &copyIn{conn: oversizeConn, done: oversizeDone}
	big := make([]byte, wire.MaxMessageSize+1)
	if _, err := oversize.execRaw([]driver.NamedValue{{Ordinal: 1, Value: big}}); err == nil ||
		!strings.Contains(err.Error(), "maximum message size") {
		t.Errorf("execRaw with an oversized chunk = %v, want a size rejection", err)
	}
	flushDone := make(chan struct{})
	flushConn := copyCovNewConn(nil, copyCovDoneSink(flushDone, errors.New("write boom")))
	flush := &copyIn{conn: flushConn, done: flushDone}
	if _, err := flush.execRaw([]driver.NamedValue{{Ordinal: 1, Value: "a"}}); err == nil {
		t.Error("execRaw accepted a failed flush")
	}
}

// TestCopyCovExecTypedGuards covers the typed-row refusals: a named parameter,
// an oversized row and a failed flush.
func TestCopyCovExecTypedGuards(t *testing.T) {
	namedDone := make(chan struct{})
	namedConn := copyCovNewConn(nil, copyCovDoneSink(namedDone, nil))
	named := &copyIn{conn: namedConn, done: namedDone, kinds: []copyKind{copyInt4}}
	if _, err := named.execTyped([]driver.NamedValue{{Name: "x", Ordinal: 1, Value: int64(1)}}); err == nil ||
		!strings.Contains(err.Error(), "named parameters") {
		t.Errorf("execTyped with a named parameter = %v, want a named-parameter rejection", err)
	}
	oversizeDone := make(chan struct{})
	oversizeConn := copyCovNewConn(nil, copyCovDoneSink(oversizeDone, nil))
	oversize := &copyIn{
		conn:   oversizeConn,
		done:   oversizeDone,
		kinds:  []copyKind{copyInt4},
		buffer: make([]byte, wire.MaxMessageSize, wire.MaxMessageSize+64),
	}
	if _, err := oversize.execTyped([]driver.NamedValue{{Ordinal: 1, Value: int64(1)}}); err == nil ||
		!strings.Contains(err.Error(), "maximum message size") {
		t.Errorf("execTyped with an oversized row = %v, want a size rejection", err)
	}
	flushDone := make(chan struct{})
	flushConn := copyCovNewConn(nil, copyCovDoneSink(flushDone, errors.New("write boom")))
	flush := &copyIn{
		conn:   flushConn,
		done:   flushDone,
		kinds:  []copyKind{copyInt4},
		buffer: make([]byte, copyBufferSize, copyBufferSize+64),
	}
	if _, err := flush.execTyped([]driver.NamedValue{{Ordinal: 1, Value: int64(1)}}); err == nil {
		t.Error("execTyped accepted a failed flush")
	}
}

// TestCopyCovCopyInCloseAndFinish covers the statement lifecycle paths that do
// not need a peer: a retired connection, a recorded stream error, a stream the
// server already ended, failed writes, a malformed status and the helpers.
func TestCopyCovCopyInCloseAndFinish(t *testing.T) {
	boom := errors.New("stream failed")
	done := make(chan struct{})
	close(done)
	if err := (&copyIn{conn: &conn{}, done: done, bad: true}).Close(); err != nil {
		t.Errorf("Close on a retired connection = %v, want nil", err)
	}
	done2 := make(chan struct{})
	close(done2)
	if err := (&copyIn{conn: &conn{}, done: done2, err: boom}).Close(); !errors.Is(err, boom) {
		t.Errorf("Close after a failed stream = %v, want %v", err, boom)
	}
	done3 := make(chan struct{})
	close(done3)
	if result, err := (&copyIn{conn: &conn{}, done: done3}).finish(); err != nil || result == nil {
		t.Errorf("finish after the server ended the stream = %v, %v, want a result and nil error", result, err)
	}
	flushDone := make(chan struct{})
	flushConn := copyCovNewConn(nil, copyCovDoneSink(flushDone, errors.New("write boom")))
	if _, err := (&copyIn{conn: flushConn, done: flushDone, buffer: []byte("1\n")}).finish(); err == nil {
		t.Error("finish accepted a failed flush")
	}
	doneDone := make(chan struct{})
	doneConn := copyCovNewConn(nil, copyCovDoneSink(doneDone, errors.New("write boom")))
	if _, err := (&copyIn{conn: doneConn, done: doneDone}).finish(); err == nil {
		t.Error("finish accepted a failed CopyDone")
	}
	abortConn := copyCovNewConn(nil, &copyCovSink{err: errors.New("write boom")})
	aborted := &copyIn{conn: abortConn, done: make(chan struct{})}
	aborted.abort(errors.New("cause"))
	if !aborted.badConn() {
		t.Error("abort ignored a failed CopyFail write")
	}
	flushErrConn := copyCovNewConn(nil, &copyCovSink{err: errors.New("write boom")})
	if err := (&copyIn{conn: flushErrConn, buffer: []byte("1\n")}).flush(); err == nil {
		t.Error("flush accepted a failed write")
	}
	done8 := make(chan struct{})
	close(done8)
	if err := (&copyIn{conn: &conn{}, done: done8, status: 'X'}).complete(); err == nil {
		t.Error("complete accepted a malformed transaction status")
	}
	done9 := make(chan struct{})
	close(done9)
	if err := (&copyIn{conn: &conn{}, done: done9, err: boom}).checkResult(); !errors.Is(err, boom) {
		t.Errorf("checkResult after a failed stream = %v, want %v", err, boom)
	}
	unsocketed := &copyIn{conn: &conn{}}
	unsocketed.arm(context.Background())
	if unsocketed.stop != nil {
		t.Error("arm installed a watcher without a socket")
	}
	if (&copyIn{done: make(chan struct{})}).doneClosed() {
		t.Error("doneClosed reported an open stream as closed")
	}
	idle := &copyIn{}
	idle.setErr(nil)
	if idle.resultError() != nil {
		t.Error("setErr recorded a nil error")
	}
	noticing := &conn{}
	noticing.inNotice.Store(1)
	if err := (&copyIn{conn: noticing}).Close(); !errors.Is(err, errNoticeReentry) {
		t.Errorf("Close during a notice = %v, want %v", err, errNoticeReentry)
	}
	if _, err := (&copyIn{}).Query(nil); err == nil {
		t.Error("Query accepted a COPY statement as a query source")
	}
}

// TestCopyCovCopyBinaryEncoderBranches covers the encoder rejections and the
// remaining scalar layouts: integer ranges, float shapes, booleans, text bytes,
// temporal kinds, UUID spellings and hex digits.
func TestCopyCovCopyBinaryEncoderBranches(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind copyKind
		val  any
	}{
		{"int2 range", copyInt2, int64(1 << 15)},
		{"int4 range", copyInt4, int64(1 << 31)},
		{"float shape", copyFloat8, "1.5"},
		{"bool shape", copyBool, "true"},
		{"temporal shape", copyTimestamp, "now"},
		{"jsonb shape", copyJSONB, int64(1)},
		{"unknown kind", copyKind(0), "x"},
	} {
		if got, err := encodeCopyBinaryValue(tc.kind, tc.val); err == nil {
			t.Errorf("%s: encodeCopyBinaryValue = %x, want an error", tc.name, got)
		}
	}
	if got, err := encodeCopyInteger(copyInt8, int64(1<<40)); err != nil {
		t.Errorf("encodeCopyInteger(int8): %v", err)
	} else if binary.BigEndian.Uint64(got) != 1<<40 {
		t.Errorf("encodeCopyInteger(int8) = %x", got)
	}
	if got, err := encodeCopyInteger(copyInt2, int64(7)); err != nil {
		t.Errorf("encodeCopyInteger(int2): %v", err)
	} else if binary.BigEndian.Uint16(got) != 7 {
		t.Errorf("encodeCopyInteger(int2) = %x", got)
	}
	if got, err := encodeCopyInteger(copyInt4, int64(7)); err != nil {
		t.Errorf("encodeCopyInteger(int4): %v", err)
	} else if binary.BigEndian.Uint32(got) != 7 {
		t.Errorf("encodeCopyInteger(int4) = %x", got)
	}
	if kind, ok := sysCopyKind(ModeOracle, "date", 4); !ok || kind != copyDateDays {
		t.Errorf("sysCopyKind(date, 4) = %v, %t, want the epoch-day encoder", kind, ok)
	}
	if got, err := encodeCopyBool(false); err != nil || len(got) != 1 || got[0] != 0 {
		t.Errorf("encodeCopyBool(false) = %x, %v, want a zero byte", got, err)
	}
	if got, err := encodeCopyText([]byte("hi")); err != nil || string(got) != "hi" {
		t.Errorf("encodeCopyText([]byte) = %q, %v, want hi", got, err)
	}
	if _, err := encodeCopyTemporal(copyTimestamptz, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), nil); err != nil {
		t.Errorf("encodeCopyTemporal(timestamptz): %v", err)
	}
	if got, ok := copyFloatValue(float32(1.5)); !ok || got != 1.5 {
		t.Errorf("copyFloatValue(float32) = %v, %t, want 1.5", got, ok)
	}
	if _, ok := copyFloatValue("x"); ok {
		t.Error("copyFloatValue accepted a string")
	}
	if _, err := encodeCopyBinaryUUID([]byte("abc")); err == nil {
		t.Error("encodeCopyBinaryUUID accepted a three-byte payload")
	}
	if _, err := encodeCopyBinaryUUID("z" + strings.Repeat("0", 31)); err == nil {
		t.Error("encodeCopyBinaryUUID accepted a bad leading hex digit")
	}
	if _, err := encodeCopyBinaryUUID(strings.Repeat("0", 31) + "z"); err == nil {
		t.Error("encodeCopyBinaryUUID accepted a bad trailing hex digit")
	}
	if _, err := encodeCopyBinaryUUID(int64(1)); err == nil {
		t.Error("encodeCopyBinaryUUID accepted a non-uuid type")
	}
	if digit, ok := copyHexDigit('A'); !ok || digit != 10 {
		t.Errorf("copyHexDigit('A') = %d, %t, want 10", digit, ok)
	}
	if _, ok := copyHexDigit('g'); ok {
		t.Error("copyHexDigit accepted a non-hex digit")
	}
}

// TestCopyCovCopyBinaryStatementParser covers every malformed marked statement
// the typed-binary parser refuses, so a hand-written statement cannot reach the
// wire with a wrong shape.
func TestCopyCovCopyBinaryStatementParser(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"unterminated identifier", `COPY "t ("a") FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker},
		{"no target relation", `COPY (a) FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker},
		{"unclosed column list", `COPY "t" ("a" ` + copyBinaryMarker},
		{"malformed column list", `COPY "t" ("a"; "b") FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker},
		{"string column", `COPY "t" ('a') FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker},
		{"empty column list", `COPY "t" () FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker},
		{"wrong direction", `COPY "t" ("a") TO STDOUT WITH (FORMAT binary) ` + copyBinaryMarker},
	} {
		if _, _, _, err := copyBinaryStatement(tc.query); err == nil {
			t.Errorf("%s: copyBinaryStatement(%q) accepted a malformed statement", tc.name, tc.query)
		}
	}
	relation, columns, marked, err := copyBinaryStatement(
		`COPY "t" ("A", b) FROM STDIN WITH (FORMAT binary) ` + copyBinaryMarker)
	if err != nil || !marked || relation != `"t"` || len(columns) != 2 || columns[0] != "A" || columns[1] != "b" {
		t.Errorf("copyBinaryStatement(quoted column) = %q, %v, %t, %v", relation, columns, marked, err)
	}
	if _, _, ok := copyRelationName(nil, 0); ok {
		t.Error("copyRelationName accepted an empty token stream")
	}
	if _, _, ok := copyRelationName([]sqlToken{{kind: sqlTokenPunctuation, text: "("}}, 0); ok {
		t.Error("copyRelationName accepted a punctuation token")
	}
	qualified := []sqlToken{
		{kind: sqlTokenWord, text: "a"},
		{kind: sqlTokenPunctuation, text: "."},
		{kind: sqlTokenPunctuation, text: "("},
	}
	if _, _, ok := copyRelationName(qualified, 0); ok {
		t.Error("copyRelationName accepted a malformed qualified name")
	}
	if got := relationPart(sqlToken{kind: sqlTokenWord, text: "AbC"}); got != "abc" {
		t.Errorf("relationPart(word) = %q, want abc", got)
	}
}

// TestCopyCovCopyBinaryKindsRefusals covers the prepare-time binary refusals: a
// statement the parser cannot read, a failed catalog query and a column the
// relation does not have.
func TestCopyCovCopyBinaryKindsRefusals(t *testing.T) {
	ctx := context.Background()
	if _, err := (&conn{txStatus: wire.StatusInTransaction}).prepareCopyIn(ctx, CopyInBinary("t")); err == nil {
		t.Error("prepareCopyIn accepted a binary statement without columns")
	}
	queryFailed := copyCovNewConn(copyCovScript(
		copyCovErrorFrame("42P01", `relation "t" does not exist`),
		copyCovReadyFrame(wire.StatusInTransaction),
	), nil)
	queryFailed.txStatus = wire.StatusInTransaction
	if _, err := queryFailed.prepareCopyIn(ctx, CopyInBinary("t", "a")); err == nil ||
		!strings.Contains(err.Error(), "resolve binary COPY columns") {
		t.Errorf("prepareCopyIn with a failed catalog query = %v, want a resolution error", err)
	}
	missing := copyCovNewConn(copyCovCatalogScript([]string{"a", "int4", "4", schemaPGCatalog}), nil)
	missing.txStatus = wire.StatusInTransaction
	if _, err := missing.prepareCopyIn(ctx, CopyInBinary("t", "b")); err == nil ||
		!strings.Contains(err.Error(), "not in relation") {
		t.Errorf("prepareCopyIn with a missing column = %v, want a relation error", err)
	}
}

// copyCovCatalogScript answers the binary column query with the given rows.
func copyCovCatalogScript(rows ...[]string) []byte {
	columns, data := catalogResponse(rows...)
	frames := [][]byte{copyCovFrame(wire.MsgRowDescription, wire.EncodeRowDescription(columns))}
	for _, row := range data {
		frames = append(frames, copyCovFrame(wire.MsgDataRow, wire.EncodeDataRow(row)))
	}
	frames = append(frames,
		copyCovFrame(wire.MsgCommandComplete, wire.EncodeCommandComplete("SELECT 1")),
		copyCovReadyFrame(wire.StatusInTransaction),
	)
	return copyCovScript(frames...)
}

// TestCopyCovCopyBinaryColumnKindsFailures covers the catalog reader failures: a
// failed query, a malformed row, a non-numeric storage length and a failed
// close.
func TestCopyCovCopyBinaryColumnKindsFailures(t *testing.T) {
	ctx := context.Background()
	queryFailed := copyCovNewConn(copyCovScript(
		copyCovErrorFrame("42P01", "missing relation"),
		copyCovReadyFrame(wire.StatusInTransaction),
	), nil)
	if _, _, err := queryFailed.copyBinaryColumnKinds(ctx, `"t"`); err == nil ||
		!strings.Contains(err.Error(), "resolve binary COPY columns") {
		t.Errorf("copyBinaryColumnKinds with a failed query = %v, want a resolution error", err)
	}
	columns, _ := catalogResponse([]string{"a", "int4", "4", schemaPGCatalog})
	malformed := copyCovNewConn(copyCovScript(
		copyCovFrame(wire.MsgRowDescription, wire.EncodeRowDescription(columns)),
		copyCovFrame(wire.MsgDataRow, []byte{0, 1, 0, 0, 0, 5, 'a'}),
	), nil)
	if _, _, err := malformed.copyBinaryColumnKinds(ctx, `"t"`); err == nil ||
		!strings.Contains(err.Error(), "read binary COPY columns") {
		t.Errorf("copyBinaryColumnKinds with a malformed row = %v, want a read error", err)
	}
	invalidLength := copyCovNewConn(copyCovScript(
		copyCovFrame(wire.MsgRowDescription, wire.EncodeRowDescription(columns)),
		copyCovFrame(wire.MsgDataRow, wire.EncodeDataRow([][]byte{
			[]byte("a"), []byte("int4"), nil, []byte(schemaPGCatalog),
		})),
		copyCovFrame(wire.MsgCommandComplete, wire.EncodeCommandComplete("SELECT 1")),
		copyCovReadyFrame(wire.StatusInTransaction),
	), nil)
	if _, _, err := invalidLength.copyBinaryColumnKinds(ctx, `"t"`); err == nil ||
		!strings.Contains(err.Error(), "invalid length") {
		t.Errorf("copyBinaryColumnKinds with a NULL length = %v, want an invalid-length error", err)
	}
	// A second result set leaves the query pending, so closing it must report
	// the payload that follows instead of silently reusing the connection.
	closeFailed := copyCovNewConn(copyCovScript(
		copyCovFrame(wire.MsgRowDescription, wire.EncodeRowDescription(columns)),
		copyCovFrame(wire.MsgDataRow, wire.EncodeDataRow([][]byte{
			[]byte("a"), []byte("int4"), []byte("4"), []byte(schemaPGCatalog),
		})),
		copyCovFrame(wire.MsgCommandComplete, wire.EncodeCommandComplete("SELECT 1")),
		copyCovFrame(wire.MsgRowDescription, wire.EncodeRowDescription(columns)),
		copyCovFrame(wire.MsgCopyData, wire.EncodeCopyData([]byte("x"))),
	), nil)
	if _, _, err := closeFailed.copyBinaryColumnKinds(ctx, `"t"`); err == nil ||
		!strings.Contains(err.Error(), "close binary COPY column query") {
		t.Errorf("copyBinaryColumnKinds with a pending result = %v, want a close error", err)
	}
}
