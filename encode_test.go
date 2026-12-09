package kingbase

import (
	"database/sql/driver"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// TestParameterCountLimitFailsBeforeSend proves a parameter batch larger than the
// protocol's int16 count is rejected before anything reaches the wire, rather
// than wrapping to a smaller count and desynchronizing the server.
func TestParameterCountLimitFailsBeforeSend(t *testing.T) {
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
	defer func() { _ = physical.Close() }()

	values := make([]driver.Value, wire.MaxShortCount+1)
	for i := range values {
		values[i] = int64(i)
	}
	_, _, err = physical.encodePlanParameters(values, nil)
	if err == nil || !strings.Contains(err.Error(), "protocol limit") {
		t.Fatalf("encodePlanParameters error = %v, want a protocol limit error", err)
	}
	if physical.netConn == nil {
		t.Error("the oversized batch retired the connection instead of failing before send")
	}
	// The largest legal batch still encodes.
	legal := make([]driver.Value, wire.MaxShortCount)
	for i := range legal {
		legal[i] = int64(i)
	}
	if params, _, err := physical.encodePlanParameters(legal, nil); err != nil || len(params) != wire.MaxShortCount {
		t.Fatalf("encodePlanParameters(%d) = %d params, %v", wire.MaxShortCount, len(params), err)
	}
}

// TestEncodeParameterScalarForms covers the scalar spellings the text encoder
// produces for the driver values a caller can pass directly.
func TestEncodeParameterScalarForms(t *testing.T) {
	cases := []struct {
		value any
		want  string
	}{
		{nil, ""},
		{int64(-7), "-7"},
		{float64(1.5), "1.5"},
		{true, "true"},
		{false, "false"},
		{"text", "text"},
		{[]byte("raw"), "raw"},
	}
	for _, testCase := range cases {
		got, err := encodeParameter(testCase.value)
		if err != nil {
			t.Errorf("encodeParameter(%#v): %v", testCase.value, err)
			continue
		}
		if string(got) != testCase.want {
			t.Errorf("encodeParameter(%#v) = %q, want %q", testCase.value, got, testCase.want)
		}
	}
	if _, err := encodeParameter(struct{}{}); err == nil {
		t.Error("encodeParameter(struct) succeeded, want an unsupported type error")
	}
}

// TestEncodePlanParametersSkipsUnverifiedTargets proves a cast whose target is
// not a qualified pg_catalog identity is ignored instead of being resolved.
func TestEncodePlanParametersSkipsUnverifiedTargets(t *testing.T) {
	connection := &conn{catalog: &typeCatalog{byOID: map[uint32]typeInfo{
		23: {schema: schemaPGCatalog, name: pgTypeInt4, kind: 'b', length: 4},
	}}}
	params, formats, err := connection.encodePlanParameters([]driver.Value{int64(7)},
		map[int]targetRef{1: {schema: "public", name: pgTypeInt4}})
	if err != nil {
		t.Fatalf("encodePlanParameters: %v", err)
	}
	if formats != nil || len(params) != 1 || string(params[0]) != "7" {
		t.Fatalf("params = %q formats %v, want the inferred text parameter", params, formats)
	}
}

// TestEncodeParametersRejectsUnsupportedValue covers the text-encoder error
// propagation out of the batch encoder.
func TestEncodeParametersRejectsUnsupportedValue(t *testing.T) {
	connection := &conn{}
	if _, _, err := connection.encodeParametersWithTypes([]driver.Value{struct{}{}}, nil); err == nil {
		t.Fatal("encodeParametersWithTypes succeeded, want an unsupported value error")
	}
}

// TestEncodeTextParameterEmptyVerifiedBytes proves an empty []byte with a
// verified target text spelling carries no bare prefix.
func TestEncodeTextParameterEmptyVerifiedBytes(t *testing.T) {
	connection := &conn{catalog: &typeCatalog{byOID: map[uint32]typeInfo{
		17: {schema: schemaPGCatalog, name: pgTypeBytea, kind: 'b', length: -1},
	}}}
	data, format, err := connection.encodeTextParameter(0, []byte{}, []uint32{17})
	if err != nil {
		t.Fatalf("encodeTextParameter: %v", err)
	}
	if format != 0 || len(data) != 0 {
		t.Fatalf("parameter = %q format %d, want an empty text value", data, format)
	}
	encoded, format, err := connection.encodeTextParameter(0, []byte{1, 2}, []uint32{17})
	if err != nil {
		t.Fatalf("encodeTextParameter(non-empty): %v", err)
	}
	if format != 0 || string(encoded) != `\x0102` {
		t.Fatalf("parameter = %q format %d, want the bytea hex literal", encoded, format)
	}
}

// TestBinaryParameterDispatchesByCatalogType covers the "no codec" and
// "handled by name" answers of the binary parameter path.
func TestBinaryParameterDispatchesByCatalogType(t *testing.T) {
	connection := &conn{mode: ModePG, catalog: &typeCatalog{byOID: map[uint32]typeInfo{
		16:   {schema: schemaPGCatalog, name: pgTypeBool, kind: 'b', length: 1},
		2950: {schema: schemaPGCatalog, name: pgTypeUUID, kind: 'b', length: 16},
	}}}
	if data, ok, err := connection.binaryParameter(999, int64(1)); ok || data != nil || err != nil {
		t.Fatalf("binaryParameter(unknown OID) = %q, %v, %v; want the text path", data, ok, err)
	}
	if data, ok, err := connection.binaryParameter(2950, "uuid"); ok || data != nil || err != nil {
		t.Fatalf("binaryParameter(uuid) = %q, %v, %v; want the text path", data, ok, err)
	}
	data, ok, err := connection.binaryParameter(16, true)
	if err != nil || !ok || len(data) != 1 || data[0] != 1 {
		t.Fatalf("binaryParameter(bool) = %q, %v, %v; want one true byte", data, ok, err)
	}
}

// TestBoolParameter covers both boolean payloads and the type guard.
func TestBoolParameter(t *testing.T) {
	for _, testCase := range []struct {
		value driver.Value
		want  byte
	}{
		{true, 1},
		{false, 0},
	} {
		data, ok, err := boolParameter(testCase.value)
		if err != nil || !ok || len(data) != 1 || data[0] != testCase.want {
			t.Errorf("boolParameter(%v) = %q, %v, %v; want %d", testCase.value, data, ok, err, testCase.want)
		}
	}
	if data, ok, err := boolParameter(int64(1)); ok || data != nil || err != nil {
		t.Errorf("boolParameter(int64) = %q, %v, %v; want the text path", data, ok, err)
	}
}

// TestIntegerParameterWidths covers each integer target, its exact payload and
// the range guards.
func TestIntegerParameterWidths(t *testing.T) {
	cases := []struct {
		name  string
		typ   string
		value int64
		want  []byte
		err   string
	}{
		{"int2", pgTypeInt2, -2, []byte{0xff, 0xfe}, ""},
		{"int2 overflow", pgTypeInt2, math.MaxInt16 + 1, nil, "overflows int2"},
		{"int8", pgTypeInt8, 1 << 40, codecCovInt64(1 << 40), ""},
		{"oid", pgTypeOid, math.MaxUint32, []byte{0xff, 0xff, 0xff, 0xff}, ""},
		{"oid overflow", pgTypeOid, math.MaxUint32 + 1, nil, "overflows oid"},
		{"int4", pgTypeInt4, 7, []byte{0, 0, 0, 7}, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			data, ok, err := integerParameter(testCase.typ, testCase.value)
			if testCase.err != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.err) {
					t.Fatalf("integerParameter = %q, %v, %v; want %q", data, ok, err, testCase.err)
				}
				return
			}
			if err != nil || !ok || string(data) != string(testCase.want) {
				t.Fatalf("integerParameter = %x, %v, %v; want %x", data, ok, err, testCase.want)
			}
		})
	}
	if data, ok, err := integerParameter(pgTypeInt4, "1"); ok || data != nil || err != nil {
		t.Errorf("integerParameter(string) = %q, %v, %v; want the text path", data, ok, err)
	}
}

// TestFloatParameterWidths covers the float8 payload, the float4 narrowing and
// its overflow guard.
func TestFloatParameterWidths(t *testing.T) {
	data, ok, err := floatParameter(pgTypeFloat8, 2.5)
	if err != nil || !ok || string(data) != string(codecCovInt64(math.Float64bits(2.5))) {
		t.Fatalf("floatParameter(float8) = %x, %v, %v; want the float8 payload", data, ok, err)
	}
	data, ok, err = floatParameter(pgTypeFloat4, 1.5)
	wantFloat4 := make([]byte, 4)
	binary.BigEndian.PutUint32(wantFloat4, math.Float32bits(1.5))
	if err != nil || !ok || string(data) != string(wantFloat4) {
		t.Fatalf("floatParameter(float4) = %x, %v, %v; want %x", data, ok, err, wantFloat4)
	}
	if _, _, err := floatParameter(pgTypeFloat4, 1e300); err == nil || !strings.Contains(err.Error(), "overflows real") {
		t.Errorf("floatParameter(float4, 1e300) error = %v, want a real overflow", err)
	}
	if data, ok, err := floatParameter(pgTypeFloat8, "2.5"); ok || data != nil || err != nil {
		t.Errorf("floatParameter(string) = %q, %v, %v; want the text path", data, ok, err)
	}
}

// TestTextParameterShapes covers the jsonb version prefix, the plain text
// spelling and the type guard.
func TestTextParameterShapes(t *testing.T) {
	data, ok, err := textParameter(pgTypeJSONB, testJSONBody)
	if err != nil || !ok || len(data) != len(testJSONBody)+1 || data[0] != 1 ||
		string(data[1:]) != testJSONBody {
		t.Fatalf("textParameter(jsonb) = %q, %v, %v; want a versioned payload", data, ok, err)
	}
	data, ok, err = textParameter(pgTypeText, testHello)
	if err != nil || !ok || string(data) != testHello {
		t.Fatalf("textParameter(text) = %q, %v, %v", data, ok, err)
	}
	if data, ok, err := textParameter(pgTypeText, []byte(testHello)); ok || data != nil || err != nil {
		t.Errorf("textParameter([]byte) = %q, %v, %v; want the text path", data, ok, err)
	}
}

// TestBytesParameterTypeGuard proves a non-[]byte value stays on the text path.
func TestBytesParameterTypeGuard(t *testing.T) {
	if data, ok, err := bytesParameter(testHello); ok || data != nil || err != nil {
		t.Errorf("bytesParameter(string) = %q, %v, %v; want the text path", data, ok, err)
	}
	if data, ok, err := bytesParameter([]byte{1}); err != nil || !ok || string(data) != "\x01" {
		t.Errorf("bytesParameter([]byte) = %q, %v, %v", data, ok, err)
	}
}

// TestTemporalParameterTypeGuards proves a non-time value stays on the text
// path for both temporal targets.
func TestTemporalParameterTypeGuards(t *testing.T) {
	if data, ok, err := timestampParameter(pgTypeTimestamp, "2026-01-02"); ok || data != nil || err != nil {
		t.Errorf("timestampParameter(string) = %q, %v, %v; want the text path", data, ok, err)
	}
	if data, ok, err := dateParameter("2026-01-02"); ok || data != nil || err != nil {
		t.Errorf("dateParameter(string) = %q, %v, %v; want the text path", data, ok, err)
	}
}

// TestDateParameterRejectsOverflow proves a calendar day that does not fit the
// wire's int32 day count fails instead of wrapping.
func TestDateParameterRejectsOverflow(t *testing.T) {
	moment := time.Date(6_000_000, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := dateParameter(moment); err == nil || !strings.Contains(err.Error(), "overflows date") {
		t.Fatalf("dateParameter = %v, want a date overflow error", err)
	}
}
