package kingbase

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// TestByteaHexParameterSpelling covers the payloads a raw text parameter cannot
// carry: empty, NUL, high bytes and a megabyte of binary.
func TestByteaHexParameterSpelling(t *testing.T) {
	large := make([]byte, 1<<20)
	for i := range large {
		large[i] = byte(i * 7)
	}
	for _, payload := range [][]byte{{}, {0x00}, {0xff, 0xfe}, large} {
		encoded := appendHexLiteral(nil, `\x`, payload)
		if len(encoded) != 2+2*len(payload) || encoded[0] != '\\' || encoded[1] != 'x' {
			t.Fatalf("appendHexLiteral(%d bytes) = %q, want a \\x prefix and hex digits", len(payload), encoded)
		}
		got, err := decodeBytea(encoded)
		if err != nil {
			t.Fatalf("decodeBytea(appendHexLiteral(%d bytes)): %v", len(payload), err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("decodeBytea(appendHexLiteral(%d bytes)) = %d bytes, want the payload", len(payload), len(got))
		}
	}
}

// TestDecodeByteaEscapeFormat covers the escape text a blob domain over bytea
// always emits: a doubled backslash and \ooo for every other byte.
func TestDecodeByteaEscapeFormat(t *testing.T) {
	cases := []struct {
		text string
		want []byte
	}{
		{"plain", []byte("plain")},
		{"A\\000", []byte{'A', 0x00}},
		{"\\\\", []byte{'\\'}},
		{"\\377\\376", []byte{0xff, 0xfe}},
		{`\x4100`, []byte{0x41, 0x00}},
	}
	for _, testCase := range cases {
		got, err := decodeBytea([]byte(testCase.text))
		if err != nil {
			t.Errorf("decodeBytea(%q): %v", testCase.text, err)
			continue
		}
		if !bytes.Equal(got, testCase.want) {
			t.Errorf("decodeBytea(%q) = %x, want %x", testCase.text, got, testCase.want)
		}
	}
}

// TestDecodeByteaRejectsMalformedHex pins that a \x prefix with non-hex digits is
// a conversion error rather than an echo of the escaped text.
func TestDecodeByteaRejectsMalformedHex(t *testing.T) {
	for _, text := range []string{`\x4`, `\xZZ`, `\x41 42`} {
		if got, err := decodeBytea([]byte(text)); err == nil {
			t.Errorf("decodeBytea(%q) = %x, want a conversion error", text, got)
		}
	}
}

// TestDecodeByteaEmptyIsNotNil keeps an empty payload distinct from NULL.
func TestDecodeByteaEmptyIsNotNil(t *testing.T) {
	for _, text := range []string{"", `\x`} {
		got, err := decodeBytea([]byte(text))
		if err != nil {
			t.Fatalf("decodeBytea(%q): %v", text, err)
		}
		if got == nil {
			t.Errorf("decodeBytea(%q) = nil, want an empty non-nil slice", text)
		}
	}
}

// TestTextSafeBytes pins the text/binary boundary: the text parameter format
// carries valid UTF-8 without an embedded NUL and nothing else.
func TestTextSafeBytes(t *testing.T) {
	large := make([]byte, 1<<20)
	for i := range large {
		large[i] = byte('a' + i%26)
	}
	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		{"empty", []byte{}, true},
		{"ascii", []byte("plain"), true},
		{"utf8 multibyte", []byte("héllo"), true},
		{"large ascii", large, true},
		{"NUL", []byte{0x00}, false},
		{"high bytes", []byte{0xff, 0xfe}, false},
		{"NUL after text", []byte("a\x00b"), false},
		{"backslash", []byte("a\\000b"), false},
		{"path with backslash", []byte(`C:\data`), false},
	}
	for _, testCase := range cases {
		if got := textSafeBytes(testCase.raw); got != testCase.want {
			t.Errorf("%s: textSafeBytes = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// binarySelectColumns is the binary form of selectColumns.
func binarySelectColumns() []wire.ColumnDescription {
	return []wire.ColumnDescription{
		{Name: "id", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 1},
		{Name: testColumnName, TypeOID: 25, TypeLen: -1, TypeMod: -1, Format: 1},
	}
}

func TestBinaryValueCodecs(t *testing.T) {
	encodeInt4 := func(v int32) []byte {
		data := make([]byte, 4)
		binary.BigEndian.PutUint32(data, uint32(v))
		return data
	}
	encodeInt8 := func(v int64) []byte {
		data := make([]byte, 8)
		binary.BigEndian.PutUint64(data, uint64(v))
		return data
	}
	timestamp := time.Date(2026, 11, 24, 10, 30, 0, 123000000, time.UTC)

	cases := []struct {
		typ    string
		data   []byte
		want   driver.Value
		exists bool
	}{
		{typ: testTypeBool, data: []byte{1}, want: true, exists: true},
		{typ: testTypeBool, data: []byte{0}, want: false, exists: true},
		{typ: "int2", data: []byte{0xff, 0xfe}, want: int64(-2), exists: true},
		{typ: testTypeInt4, data: encodeInt4(7), want: int64(7), exists: true},
		{typ: "int8", data: encodeInt8(1 << 40), want: int64(1 << 40), exists: true},
		{typ: "float4", data: encodeInt4(int32(math.Float32bits(1.5))), want: 1.5, exists: true},
		{typ: "float8", data: encodeInt8(int64(math.Float64bits(2.5))), want: 2.5, exists: true},
		{typ: "text", data: []byte(testHello), want: testHello, exists: true},
		{typ: pgTypeBytea, data: []byte{1, 2}, want: []byte{1, 2}, exists: true},
		{typ: "jsonb", data: append([]byte{1}, []byte(testJSONBody)...), want: testJSONBody, exists: true},
		{typ: "date", data: encodeInt4(0), want: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), exists: true},
		{
			typ:    pgTypeTimestamptz,
			data:   encodeInt8(timestamp.Sub(pgEpoch).Microseconds()),
			want:   timestamp,
			exists: true,
		},
		{
			typ:    "uuid",
			data:   []byte{0xde, 0xad, 0xbe, 0xef, 0, 1, 0, 2, 0, 3, 0, 4, 0, 5, 6, 7},
			want:   "deadbeef-0001-0002-0003-000400050607",
			exists: true,
		},
		{typ: pgTypeNumeric, data: encodeInt4(42), exists: false},
	}
	for _, tc := range cases {
		t.Run(tc.typ, func(t *testing.T) {
			got, ok := binaryValue(ModePG, schemaPGCatalog, tc.typ, tc.data)
			if ok != tc.exists {
				t.Fatalf("binaryValue(%s) exists = %v, want %v", tc.typ, ok, tc.exists)
			}
			if !tc.exists {
				return
			}
			if !valuesEqual(got, tc.want) {
				t.Fatalf("binaryValue(%s) = %#v, want %#v", tc.typ, got, tc.want)
			}
		})
	}
}

func valuesEqual(got, want driver.Value) bool {
	switch want := want.(type) {
	case []byte:
		gotBytes, ok := got.([]byte)
		return ok && string(gotBytes) == string(want)
	case time.Time:
		gotTime, ok := got.(time.Time)
		return ok && gotTime.Equal(want)
	default:
		return got == want
	}
}

func TestPreparedStatementBinaryResultsDisabled(t *testing.T) {
	const query = "SELECT id, name FROM t WHERE id = $1"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, query, []uint32{23}) {
			return
		}
		if !readBind(peer, "kb_stmt_0", []string{"7"}, true, nil) {
			return
		}
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.RowDescription(selectColumns())
		_ = peer.DataRow([][]byte{[]byte("7"), []byte("alice")})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "disable_prepared_binary_result=true")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	rows, err := statement.QueryContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: int64(7)}})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := rows.Next(dest); err != nil || dest[0] != int64(7) || dest[1] != testUser {
		t.Fatalf("row = %v, err %v", dest, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

func TestBinaryParameters(t *testing.T) {
	const query = "UPDATE t SET name = $1, id = $2, at = $3"
	moment := time.Date(2026, 11, 24, 10, 30, 0, 0, time.UTC)
	wantMicros := make([]byte, 8)
	binary.BigEndian.PutUint64(wantMicros, uint64(moment.Sub(pgEpoch).Microseconds()))
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, query, []uint32{25, 23, 1184}) {
			return
		}
		if !readBindRaw(peer, "kb_stmt_0",
			[][]byte{[]byte(testBob), {0, 0, 0, 7}, wantMicros},
			[]int16{1, 1, 1}, false, nil) {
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

	physical, err := connectPeer(t, srv, "binary_parameters=true")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	result, err := statement.ExecContext(context.Background(), []driver.NamedValue{
		{Ordinal: 1, Value: testBob},
		{Ordinal: 2, Value: int64(7)},
		{Ordinal: 3, Value: moment},
	})
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("RowsAffected = %d, %v", affected, err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

func TestBinaryParameterOverflow(t *testing.T) {
	const query = "SELECT $1"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, query, []uint32{23}) {
			return
		}
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "binary_parameters=true")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	_, err = statement.ExecContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: int64(1 << 40)}})
	if err == nil || !strings.Contains(err.Error(), "overflows int4") {
		t.Fatalf("error = %v, want int4 overflow error", err)
	}
	if physical.netConn == nil {
		t.Error("overflow retired the connection before sending")
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// binaryBindParameters starts a scripted peer that prepares one parameter of
// paramOID and, when want is non-nil, asserts the binary Bind payload before
// completing the UPDATE. An overflow must fail before anything is sent, so the
// peer reads the statement Close directly.
func binaryBindParameters(t *testing.T, paramOID uint32, want []byte) (*conn, *stmt) {
	t.Helper()
	const query = "UPDATE t SET v = $1"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, query, []uint32{paramOID}) {
			return
		}
		if want != nil {
			if !readBindRaw(peer, "kb_stmt_0", [][]byte{want}, []int16{1}, false, nil) {
				return
			}
			_ = peer.WriteMessage(wire.MsgBindComplete, nil)
			_ = peer.CommandComplete("UPDATE 1")
			_ = peer.ReadyForQuery(wire.StatusIdle)
		}
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "binary_parameters=true")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	return physical, prepared.(*stmt)
}

// TestBinaryTimestampParameterUsesWallClock proves a timestamp (without time
// zone) parameter keeps the caller's wall-clock fields instead of shifting the
// instant through UTC.
func TestBinaryTimestampParameterUsesWallClock(t *testing.T) {
	wall := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	moment := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 8*60*60))
	want := make([]byte, 8)
	binary.BigEndian.PutUint64(want, uint64(wall.UnixMicro()-pgEpoch.UnixMicro()))
	physical, statement := binaryBindParameters(t, 1114, want)
	if _, err := statement.ExecContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: moment}}); err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// TestBinaryTimestampParameterRejectsOverflow proves an instant outside the
// int64 microsecond range fails before anything is sent instead of being encoded
// as a far-off timestamp by a silent UnixMicro wrap.
func TestBinaryTimestampParameterRejectsOverflow(t *testing.T) {
	for _, testCase := range []struct {
		name string
		oid  uint32
	}{
		{"timestamp", 1114},
		{pgTypeTimestamptz, 1184},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			physical, statement := binaryBindParameters(t, testCase.oid, nil)
			moment := time.Date(300000, 1, 1, 0, 0, 0, 0, time.UTC)
			_, err := statement.ExecContext(context.Background(),
				[]driver.NamedValue{{Ordinal: 1, Value: moment}})
			if err == nil || !strings.Contains(err.Error(), "overflows timestamp") {
				t.Fatalf("error = %v, want a timestamp overflow error", err)
			}
			if physical.netConn == nil {
				t.Error("the overflow retired the connection before sending")
			}
			if err := statement.Close(); err != nil {
				t.Fatalf("statement.Close: %v", err)
			}
			_ = physical.Close()
		})
	}
}

// TestBinaryEmptyValueIsNotNil proves a zero-length binary value stays a
// non-nil slice, so it is distinguishable from SQL NULL in every decoder path.
func TestBinaryEmptyValueIsNotNil(t *testing.T) {
	byteaDecoder := typeDecoder(ModePG, "pg_catalog", "bytea", 1, nil)
	bytea, err := byteaDecoder(nil)
	if err != nil {
		t.Fatalf("bytea decoder: %v", err)
	}
	modeValue, ok := binaryValue(ModeSQLServer, schemaSys, sysTypeBinary, nil)
	if !ok {
		t.Fatal("binaryValue did not decode an empty sys binary value")
	}
	for _, testCase := range []struct {
		name  string
		value driver.Value
	}{
		{"bytea", bytea},
		{"mode bytes", modeValue},
		{"opaque binary", decodeValue(1, nil)},
	} {
		bytes, ok := testCase.value.([]byte)
		if !ok || bytes == nil || len(bytes) != 0 {
			t.Errorf("%s: empty binary value = %#v, want a non-nil empty []byte", testCase.name, testCase.value)
		}
	}
}

// TestBinaryTimestampParameterChecksEncodedWallClock proves the overflow guard
// checks the wall clock a timestamp without time zone actually encodes: a value
// near the upper bound whose instant fits but whose local fields do not is
// rejected instead of wrapping.
func TestBinaryTimestampParameterChecksEncodedWallClock(t *testing.T) {
	inside := maxTimestampInstant.Add(-time.Hour)
	shifted := inside.In(time.FixedZone("plus14", 14*60*60))
	if _, _, err := timestampParameter(pgTypeTimestamp, shifted); err == nil ||
		!strings.Contains(err.Error(), "overflows timestamp") {
		t.Fatalf("timestampParameter = %v, want a timestamp overflow error", err)
	}
}

// TestBinaryDateParameterUsesWallClock proves a date parameter keeps the
// caller's calendar date instead of the UTC date of the same instant.
func TestBinaryDateParameterUsesWallClock(t *testing.T) {
	// 2026-01-02 00:30 at +08 is still 2026-01-01 in UTC.
	moment := time.Date(2026, 1, 2, 0, 30, 0, 0, time.FixedZone("x", 8*60*60))
	want := make([]byte, 4)
	binary.BigEndian.PutUint32(want, 9498) // 2000-01-01 -> 2026-01-02
	physical, statement := binaryBindParameters(t, 1082, want)
	if _, err := statement.ExecContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: moment}}); err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// TestBinaryFloat4RejectsOverflow proves a value that cannot be represented as
// float32 fails before sending instead of being stored as infinity.
func TestBinaryFloat4RejectsOverflow(t *testing.T) {
	physical, statement := binaryBindParameters(t, 700, nil)
	_, err := statement.ExecContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: float64(1e300)}})
	if err == nil || !strings.Contains(err.Error(), "overflows real") {
		t.Fatalf("error = %v, want a real overflow error", err)
	}
	if physical.netConn == nil {
		t.Error("the overflow retired the connection before sending")
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// TestBinaryOIDParameterAcceptsFullRange proves an oid parameter keeps its
// unsigned 32-bit range instead of the int32 limit of int4.
func TestBinaryOIDParameterAcceptsFullRange(t *testing.T) {
	want := []byte{0xb2, 0xd0, 0x5e, 0x00} // 3000000000
	physical, statement := binaryBindParameters(t, 26, want)
	if _, err := statement.ExecContext(context.Background(),
		[]driver.NamedValue{{Ordinal: 1, Value: int64(3_000_000_000)}}); err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

// TestSystemIdentifierBinaryParity proves oid/xid/cid decode to the same value
// in text and binary format, including values above the int32 boundary.
func TestSystemIdentifierBinaryParity(t *testing.T) {
	const unsigned = int64(3_000_000_000)
	const text = "3000000000"
	raw := make([]byte, 4)
	binary.BigEndian.PutUint32(raw, uint32(unsigned))
	for _, name := range []string{pgTypeOid, pgTypeXid, pgTypeCid} {
		textValue, ok, err := textValue(ModePG, schemaPGCatalog, name, []byte(text), nil)
		if err != nil || !ok || textValue != unsigned {
			t.Errorf("%s text value = %#v, %v, %v, want %d", name, textValue, ok, err, unsigned)
		}
		binaryValue, ok := binaryValue(ModePG, schemaPGCatalog, name, raw)
		if !ok || binaryValue != unsigned {
			t.Errorf("%s binary value = %#v, %v, want %d", name, binaryValue, ok, unsigned)
		}
	}
}

func TestXMLBinaryIsText(t *testing.T) {
	const document = `<root attr="v">text</root>`
	value, ok := binaryValue(ModePG, schemaPGCatalog, pgTypeXML, []byte(document))
	if !ok || value != document {
		t.Errorf("binaryValue(xml) = %#v, %v, want the exact text", value, ok)
	}
	if !binaryLayoutKnown(ModePG, schemaPGCatalog, pgTypeXML) {
		t.Fatal("xml binary layout is not known")
	}
	if got := scanType(ModePG, schemaPGCatalog, pgTypeXML, 1); got != reflect.TypeOf("") {
		t.Errorf("xml binary scan type = %v, want string", got)
	}
}

// TestFloat4TextMatchesBinary proves the text and binary paths report the same
// value for a float4 column instead of a value with float64 precision.
func TestFloat4TextMatchesBinary(t *testing.T) {
	text, ok, err := textValue(ModePG, schemaPGCatalog, pgTypeFloat4, []byte("0.1"), nil)
	if !ok || err != nil {
		t.Fatalf("textValue(float4 0.1) = %v, %v", text, err)
	}
	encoded := binary.BigEndian.AppendUint32(nil, math.Float32bits(0.1))
	decoded, ok := binaryValue(ModePG, schemaPGCatalog, pgTypeFloat4, encoded)
	if !ok {
		t.Fatal("binaryValue(float4) returned no value")
	}
	if text != decoded {
		t.Errorf("float4 0.1 = %v as text, %v as binary; want one value", text, decoded)
	}
}

// TestDateTargetTextMatchesBinary proves a time.Time bound to a verified date
// target is sent as the same calendar day the binary layout encodes.
func TestDateTargetTextMatchesBinary(t *testing.T) {
	const oidDate = 1082
	connection := &conn{mode: ModePG, catalog: &typeCatalog{byOID: map[uint32]typeInfo{
		oidDate: {schema: schemaPGCatalog, name: pgTypeDate, kind: 'b', length: 4},
	}}}
	moment := time.Date(2024, 1, 2, 0, 30, 0, 0, time.FixedZone("CST", 8*3600))
	encoded, format, err := connection.encodeTextParameter(0, moment, []uint32{oidDate})
	if err != nil {
		t.Fatalf("encodeTextParameter: %v", err)
	}
	if format != 0 {
		t.Errorf("parameter format = %d, want text", format)
	}
	if got := string(encoded); got != "2024-01-02" {
		t.Errorf("date parameter = %q, want the calendar date", got)
	}
	binaryData, ok, err := connection.binaryParameter(oidDate, moment)
	if err != nil || !ok {
		t.Fatalf("binaryParameter(date) = %v, %v", ok, err)
	}
	days := int32(binary.BigEndian.Uint32(binaryData))
	wallClock := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(days))
	if got := wallClock.Format("2006-01-02"); got != string(encoded) {
		t.Errorf("binary layout day = %s, text spelling = %s", got, encoded)
	}
	// Without a verified target the timestamp spelling stays.
	untargeted, _, err := connection.encodeTextParameter(0, moment, nil)
	if err != nil {
		t.Fatalf("encodeTextParameter(no target): %v", err)
	}
	if !strings.Contains(string(untargeted), "00:30:00") {
		t.Errorf("untargeted parameter = %q, want a timestamp", untargeted)
	}
}
