package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// routineCovRows is a scripted driver.Rows for pure unit tests of the code that
// consumes a result set. Each Next call advances one row; errAt selects the
// index where err is returned instead of a row, and closeErr is returned by
// Close.
type routineCovRows struct {
	columns  []string
	rows     [][]driver.Value
	errAt    int
	err      error
	closeErr error
	index    int
}

func (r *routineCovRows) Columns() []string { return r.columns }

func (r *routineCovRows) Close() error { return r.closeErr }

func (r *routineCovRows) Next(dest []driver.Value) error {
	if r.err != nil && r.index == r.errAt {
		return r.err
	}
	if r.index >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.index])
	r.index++
	return nil
}

func TestStartsWithSQLInsertTrivia(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  bool
	}{
		{"plain", "INSERT INTO t VALUES (1)", true},
		{"keyword only", "insert", true},
		{"leading whitespace", " \t\r\nINSERT", true},
		{"line comment", "-- note\nINSERT INTO t", true},
		{"block comment", "/* note */ INSERT", true},
		{"nested block comment", "/* a /* b */ c */ insert", true},
		{"unterminated block comment", "/* note", false},
		{"line comment only", "-- note", false},
		{"other statement", "SELECT 1", false},
		{"identifier continuation", "inserts", false},
		{"empty", "", false},
		{"short prefix", "INSE", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := startsWithSQLInsert(testCase.query); got != testCase.want {
				t.Errorf("startsWithSQLInsert(%q) = %t, want %t", testCase.query, got, testCase.want)
			}
		})
	}
}

func TestTokenizeSQLStringAndIdentifierForms(t *testing.T) {
	tokens, err := tokenizeSQL(
		`SELECT E'a\'b', U&'C:\' UESCAPE '!', 'it''s', $$body$$, $tag$b$tag$, "a""b", $1`)
	if err != nil {
		t.Fatalf("tokenizeSQL: %v", err)
	}
	var stringsSeen, quotedSeen int
	var quotedText string
	for _, token := range tokens {
		switch token.kind {
		case sqlTokenString:
			stringsSeen++
		case sqlTokenQuotedIdentifier:
			quotedSeen++
			quotedText = token.text
		}
	}
	if stringsSeen != 6 {
		t.Errorf("string tokens = %d, want 6", stringsSeen)
	}
	if quotedSeen != 1 || quotedText != `a"b` {
		t.Errorf("quoted identifier = %d %q, want one token a\"b", quotedSeen, quotedText)
	}

	for _, query := range []string{
		`'unterminated`,
		`E'unterminated`,
		`U&'unterminated`,
		`"unterminated`,
		`/* unterminated`,
	} {
		if _, err := tokenizeSQL(query); err == nil {
			t.Errorf("tokenizeSQL(%q) succeeded, want a lexical error", query)
		}
	}
}

func TestDecodeQuotedIdentifierDoubledQuote(t *testing.T) {
	value, end, err := decodeQuotedIdentifier(`"a""b"`, 0)
	if err != nil || value != `a"b` || end != len(`"a""b"`) {
		t.Fatalf("decodeQuotedIdentifier = %q %d %v, want a\"b at the end", value, end, err)
	}
	if _, _, err := decodeQuotedIdentifier(`"abc`, 0); err == nil {
		t.Error("decodeQuotedIdentifier accepted an unterminated identifier")
	}
}

func TestParseGeneratedInsertShapeBranches(t *testing.T) {
	unsupported := []string{
		"INSERT INTO",
		"INSERT INTO ( VALUES (1)",
		"INSERT INTO a.",
		"INSERT INTO a.( VALUES (1)",
		"INSERT INTO t (a VALUES (1)",
		"INSERT INTO t VALUES",
		"INSERT INTO t VALUES (1",
		"INSERT INTO t VALUES (1) extra",
	}
	for _, query := range unsupported {
		if _, insert, err := parseGeneratedInsert(query); err == nil || insert {
			t.Errorf("parseGeneratedInsert(%q) = %v/%v, want an unsupported-form error", query, insert, err)
		}
	}

	nonInsert := []string{
		"",
		"-- comment only",
		"SELECT 'unterminated",
		"/* unterminated",
	}
	for _, query := range nonInsert {
		if _, insert, err := parseGeneratedInsert(query); err != nil || insert {
			t.Errorf("parseGeneratedInsert(%q) = %v/%v, want a non-INSERT without error", query, insert, err)
		}
	}

	malformedInsert := []string{
		`INSERT INTO t VALUES ('unterminated)`,
		`INSERT INTO t VALUES (E'unterminated)`,
		`INSERT INTO t VALUES (U&'unterminated)`,
		`INSERT INTO "unterminated VALUES (1)`,
		`INSERT INTO t VALUES (1) /* unterminated`,
		`  INSERT INTO t VALUES (1) /* unterminated`,
		"-- note\nINSERT INTO t VALUES (1) /* unterminated",
		`/* note */ INSERT INTO t VALUES (1) /* unterminated`,
	}
	for _, query := range malformedInsert {
		if _, _, err := parseGeneratedInsert(query); err == nil {
			t.Errorf("parseGeneratedInsert(%q) succeeded, want a tokenization error", query)
		}
	}

	accepted := []struct {
		query string
		table string
	}{
		{`INSERT INTO t VALUES ($$body$$)`, "t"},
		{`INSERT INTO "a""b" VALUES (1)`, `"a""b"`},
		{`INSERT INTO t VALUES ('it''s')`, "t"},
		{`INSERT INTO t VALUES (U&'x')`, "t"},
		{`INSERT INTO t VALUES (e'\'')`, "t"},
	}
	for _, testCase := range accepted {
		target, insert, err := parseGeneratedInsert(testCase.query)
		if err != nil || !insert {
			t.Fatalf("parseGeneratedInsert(%q) = %v/%v, want an INSERT", testCase.query, insert, err)
		}
		if got := target.regclass(); got != testCase.table {
			t.Errorf("regclass(%q) = %q, want %q", testCase.query, got, testCase.table)
		}
	}
}

func TestParseGeneratedIDValueBranches(t *testing.T) {
	cases := []struct {
		text    string
		want    int64
		wantErr bool
	}{
		{"1.00", 1, false},
		{"-.000", 0, false},
		{"+.0", 0, false},
		{"1.5", 0, true},
		{"abc", 0, true},
		{"9223372036854775808", 0, true},
	}
	for _, testCase := range cases {
		value, err := parseGeneratedIDValue([]byte(testCase.text))
		if testCase.wantErr {
			if err == nil {
				t.Errorf("parseGeneratedIDValue(%q) = %d, want a rejection", testCase.text, value)
			}
			continue
		}
		if err != nil || value != testCase.want {
			t.Errorf("parseGeneratedIDValue(%q) = %d, %v, want %d", testCase.text, value, err, testCase.want)
		}
	}
}

func TestIsNextvalDefaultForms(t *testing.T) {
	cases := map[string]bool{
		"nextval('s')":             true,
		" NEXTVAL ('s')":           true,
		"pg_catalog.nextval('s')":  true,
		"pg_catalog.nextval ('s')": true,
		"now()":                    false,
		"":                         false,
		"select nextval('s')":      false,
		"nextval_custom('s')":      false,
	}
	for expression, want := range cases {
		if got := isNextvalDefault(expression); got != want {
			t.Errorf("isNextvalDefault(%q) = %t, want %t", expression, got, want)
		}
	}
}

func TestFoldIdentifierFoldsASCIIOnly(t *testing.T) {
	cases := map[string]string{
		"ABC":  "abc",
		"aBc":  "abc",
		"ÄÖÜ":  "ÄÖÜ",
		"a1$Z": "a1$z",
	}
	for input, want := range cases {
		if got := foldIdentifier(input); got != want {
			t.Errorf("foldIdentifier(%q) = %q, want %q", input, got, want)
		}
	}
}

// routineCovServeQueryError answers the next simple query with a server error.
func routineCovServeQueryError(peer *testpeer.Conn, code, message string) bool {
	if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
		return false
	}
	_ = peer.ErrorResponse(
		wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
		wire.ErrorField{Code: wire.ErrorCode, Value: code},
		wire.ErrorField{Code: wire.ErrorMessage, Value: message},
	)
	return peer.ReadyForQuery(wire.StatusIdle) == nil
}

// routineCovServeRelationResult answers the relation-existence query in the
// shape the named variant needs.
func routineCovServeRelationResult(peer *testpeer.Conn, variant string) bool {
	if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
		return false
	}
	boolColumn := []wire.ColumnDescription{
		{Name: "exists", TypeOID: 16, TypeLen: 1, TypeMod: -1, Format: 0},
	}
	switch variant {
	case "query error":
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement"},
		)
	case "no rows":
		_ = peer.RowDescription(boolColumn)
		_ = peer.CommandComplete("SELECT 0")
	case "next error":
		_ = peer.RowDescription(boolColumn)
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement"},
		)
	case "close error":
		_ = peer.RowDescription(boolColumn)
		_ = peer.DataRow([][]byte{[]byte("t")})
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement"},
		)
	case "null":
		_ = peer.RowDescription(boolColumn)
		_ = peer.DataRow([][]byte{nil})
		_ = peer.CommandComplete("SELECT 1")
	case "text":
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "exists", TypeOID: 25, TypeLen: -1, TypeMod: -1, Format: 0},
		})
		_ = peer.DataRow([][]byte{[]byte("t")})
		_ = peer.CommandComplete("SELECT 1")
	default:
		peer.Errorf("unknown relation variant %q", variant)
		return false
	}
	return peer.ReadyForQuery(wire.StatusIdle) == nil
}

func TestLastInsertIDResolveQueryError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !routineCovServeQueryError(peer, "42P01", "relation does not exist") {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
	if !errors.Is(err, ErrLastInsertIDUnavailable) || !strings.Contains(err.Error(), "resolve generated column") {
		t.Fatalf("ExecContext error = %v, want a wrapped resolve failure", err)
	}
}

func TestLastInsertIDResolveReadError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(generatedMetadataColumns())
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
	if !errors.Is(err, ErrLastInsertIDUnavailable) || !strings.Contains(err.Error(), "read generated column") {
		t.Fatalf("ExecContext error = %v, want a read failure", err)
	}
}

func TestLastInsertIDResolveInvalidType(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !serveGeneratedMetadata(peer, [][5]string{{"id", "0", "a", "", ""}}) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
	if !errors.Is(err, ErrLastInsertIDUnavailable) || !strings.Contains(err.Error(), "invalid generated column type") {
		t.Fatalf("ExecContext error = %v, want an invalid-type failure", err)
	}
}

func TestLastInsertIDResolveCloseError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		_ = peer.RowDescription(generatedMetadataColumns())
		_ = peer.DataRow([][]byte{[]byte("id"), []byte("20"), []byte("a"), []byte(""), []byte("")})
		_ = peer.CommandComplete("SELECT 1")
		// A pending second result set makes Next report io.EOF, so the failure
		// below belongs to Close instead of to the row scan.
		_ = peer.RowDescription(generatedMetadataColumns())
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverityFatal},
			wire.ErrorField{Code: wire.ErrorCode, Value: "57014"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "canceling statement"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
	if !errors.Is(err, ErrLastInsertIDUnavailable) || !strings.Contains(err.Error(), "close generated column query") {
		t.Fatalf("ExecContext error = %v, want a close failure", err)
	}
}

func TestLastInsertIDRelationExistsBranches(t *testing.T) {
	cases := []struct {
		name    string
		variant string
		want    string
	}{
		{"query error", "query error", "check relation"},
		{"no rows", "no rows", "does not exist"},
		{"next error", "next error", "check relation"},
		{"close error", "close error", "check relation"},
		{"null answer", "null", "does not exist"},
		{"text answer", "text", "has no generated or identity column"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				if !startupOK(peer) {
					return
				}
				if !serveGeneratedMetadata(peer, nil) {
					return
				}
				if !routineCovServeRelationResult(peer, testCase.variant) {
					return
				}
				waitTerminate(peer)
			})
			physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			_, err = physical.ExecContext(context.Background(), "INSERT INTO t VALUES (1)", nil)
			if !errors.Is(err, ErrLastInsertIDUnavailable) || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("ExecContext error = %v, want %q", err, testCase.want)
			}
		})
	}
}

func TestLastInsertIDNonInsertPassesThrough(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		statement, err := wire.DecodeQuery(payload)
		if err != nil || statement != "SELECT 1" {
			peer.Errorf("statement = %q err %v, want the unchanged non-INSERT", statement, err)
			return
		}
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "get_last_insert_id=yes")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	result, err := physical.ExecContext(context.Background(), "SELECT 1", nil)
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if _, err := result.LastInsertId(); !errors.Is(err, ErrLastInsertIDUnavailable) {
		t.Fatalf("LastInsertId error = %v, want ErrLastInsertIDUnavailable", err)
	}
}
