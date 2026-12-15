package kingbase

import (
	"encoding/binary"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// codecCovInt64 renders one big-endian uint64 as the 8-byte payload the binary
// decoders read. Wide and narrow widths share the helper because every caller
// builds an integer payload.
func codecCovInt64(value uint64) []byte {
	data := make([]byte, 8)
	binary.BigEndian.PutUint64(data, value)
	return data
}

// TestTextValueCatalogGuards covers the two "no codec" schema answers: an
// unverified sys name and a schema outside both qualified namespaces.
func TestTextValueCatalogGuards(t *testing.T) {
	cases := []struct {
		name   string
		mode   CompatibilityMode
		schema string
		typ    string
	}{
		{"unverified sys type", ModeMySQL, schemaSys, "nchar"},
		{"unqualified schema", ModePG, "public", pgTypeInt4},
		{"unknown pg type", ModePG, schemaPGCatalog, "weird_suffix_type"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			value, ok, err := textValue(testCase.mode, testCase.schema, testCase.typ, []byte("1"), nil)
			if ok || err != nil || value != nil {
				t.Fatalf("textValue = %#v, %v, %v; want no codec", value, ok, err)
			}
		})
	}
}

// TestTextValueConversionErrors covers every pg_catalog parser that reports a
// typed conversion error instead of coercing malformed text.
func TestTextValueConversionErrors(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		data string
	}{
		{"bool", pgTypeBool, "maybe"},
		{"int2 over", pgTypeInt2, "40000"},
		{"int4 over", pgTypeInt4, "3000000000"},
		{"oid negative", pgTypeOid, "-1"},
		{"int4", pgTypeInt4, "x"},
		{"tinyint", pgTypeTinyint, "999"},
		{"float8", pgTypeFloat8, "x"},
		{"float4", pgTypeFloat4, "1e999"},
		{"bytea", pgTypeBytea, `\xzz`},
		{"date", pgTypeDate, "nope"},
		{"timestamp", pgTypeTimestamp, "nope"},
		{"timestamptz", pgTypeTimestamptz, "nope"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			value, ok, err := textValue(ModePG, schemaPGCatalog, testCase.typ, []byte(testCase.data), nil)
			if !ok || value != nil || err == nil {
				t.Fatalf("textValue = %#v, %v, %v; want a conversion error", value, ok, err)
			}
		})
	}
}

// TestDatetimeBinaryValueRejectsMalformedLayout covers the mode datetime
// decoder's length and range guards.
func TestDatetimeBinaryValueRejectsMalformedLayout(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"short", make([]byte, 7)},
		{"long", make([]byte, 9)},
		{"out of range", codecCovInt64(math.MaxInt64)},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if value, ok := datetimeBinaryValue(testCase.data); ok || value != nil {
				t.Fatalf("datetimeBinaryValue = %#v, %v; want no value", value, ok)
			}
		})
	}
}

// TestModeScanTypeOpaqueAndBinaryDatetime pins the two scanType answers the
// mode layer returns for a datetime payload and an unknown codec.
func TestModeScanTypeOpaqueAndBinaryDatetime(t *testing.T) {
	if got := modeScanType(modeCodecDatetime, 1); got != reflect.TypeOf([]byte(nil)) {
		t.Errorf("modeScanType(datetime, binary) = %v, want []byte", got)
	}
	if got := modeScanType(modeCodec(200), 0); got != reflect.TypeOf("") {
		t.Errorf("modeScanType(unknown, text) = %v, want string", got)
	}
	if got := modeScanType(modeCodec(200), 1); got != reflect.TypeOf([]byte(nil)) {
		t.Errorf("modeScanType(unknown, binary) = %v, want []byte", got)
	}
}

// TestScanTypeFieldFallbacks covers the scan-type answers that stay opaque or
// select a specific codec by wire format.
func TestScanTypeFieldFallbacks(t *testing.T) {
	cases := []struct {
		name   string
		mode   CompatibilityMode
		schema string
		typ    string
		format int16
		want   reflect.Type
	}{
		{"unverified sys type", ModeMySQL, schemaSys, "nchar", 0, reflect.TypeOf("")},
		{"unqualified schema", ModePG, "public", pgTypeInt4, 0, reflect.TypeOf("")},
		{"binary bool", ModePG, schemaPGCatalog, pgTypeBool, 1, reflect.TypeOf(true)},
		{"binary float8", ModePG, schemaPGCatalog, pgTypeFloat8, 1, reflect.TypeOf(float64(0))},
		{"binary unknown", ModePG, schemaPGCatalog, "weird_suffix_type", 1, reflect.TypeOf([]byte(nil))},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := scanType(testCase.mode, testCase.schema, testCase.typ, testCase.format); got != testCase.want {
				t.Errorf("scanType = %v, want %v", got, testCase.want)
			}
		})
	}
}

// TestParseBoolSpellings pins the permissive parser used where the server's own
// boolean spelling is expected.
func TestParseBoolSpellings(t *testing.T) {
	for _, value := range []string{"t", textTrue, "y", "yes", "1"} {
		if !parseBool(value) {
			t.Errorf("parseBool(%q) = false, want true", value)
		}
	}
	for _, value := range []string{"f", textFalse, "n", "no", "0", ""} {
		if parseBool(value) {
			t.Errorf("parseBool(%q) = true, want false", value)
		}
	}
}

// TestDecodeByteaKeepsUnrecognizedEscape proves a backslash that starts neither
// a doubled backslash nor an octal run stays a literal byte.
func TestDecodeByteaKeepsUnrecognizedEscape(t *testing.T) {
	got, err := decodeBytea([]byte(`\z`))
	if err != nil {
		t.Fatalf("decodeBytea: %v", err)
	}
	if string(got) != `\z` {
		t.Errorf("decodeBytea = %q, want the literal bytes", got)
	}
}

// TestTextConversionErrorIsBounded proves a long malformed value is truncated
// in the diagnostic instead of echoing an entire payload.
func TestTextConversionErrorIsBounded(t *testing.T) {
	long := strings.Repeat("9", 200)
	err := textConversionError(pgTypeInt4, []byte(long))
	if err == nil || !strings.Contains(err.Error(), "int4") {
		t.Fatalf("textConversionError = %v, want a named conversion error", err)
	}
	if strings.Contains(err.Error(), long) {
		t.Error("diagnostic echoed the whole value instead of a bounded prefix")
	}
}

// TestWideTemporalYearOverflow covers a year run too long for Atoi, which must
// fall back to the unparsed form instead of wrapping.
func TestWideTemporalYearOverflow(t *testing.T) {
	if _, _, ok := wideTemporalYear("99999999999999999999-01-01"); ok {
		t.Error("wideTemporalYear accepted an unrepresentable year")
	}
}

// TestBinaryLayoutKnownGuards covers the three "no verified layout" answers.
func TestBinaryLayoutKnownGuards(t *testing.T) {
	cases := []struct {
		name   string
		mode   CompatibilityMode
		schema string
		typ    string
	}{
		{"unverified sys type", ModeMySQL, schemaSys, "nchar"},
		{"unqualified schema", ModePG, "public", pgTypeInt4},
		{"unknown pg type", ModePG, schemaPGCatalog, "weird_suffix_type"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if binaryLayoutKnown(testCase.mode, testCase.schema, testCase.typ) {
				t.Error("binaryLayoutKnown = true, want no verified layout")
			}
		})
	}
}

// TestBinaryValueCatalogGuards covers the schema guards of the binary decoder.
func TestBinaryValueCatalogGuards(t *testing.T) {
	if value, ok := binaryValue(ModePG, schemaSys, pgTypeTinyint, []byte{1}); ok || value != nil {
		t.Errorf("binaryValue(sys in pg mode) = %#v, %v; want no codec", value, ok)
	}
	if value, ok := binaryValue(ModePG, "public", pgTypeInt4, []byte{0, 0, 0, 1}); ok || value != nil {
		t.Errorf("binaryValue(unqualified) = %#v, %v; want no codec", value, ok)
	}
}

// TestBinaryDecoderRejectsUnknownAndShortLayouts covers the fall-through and
// short-payload answers of the binary family.
func TestBinaryDecoderRejectsUnknownAndShortLayouts(t *testing.T) {
	cases := []struct {
		name string
		typ  string
		data []byte
	}{
		{"unknown pg type", "weird_suffix_type", nil},
		{"short int8", pgTypeInt8, []byte{1}},
		{"short float4", pgTypeFloat4, []byte{1, 2, 3}},
		{"short float8", pgTypeFloat8, []byte{1, 2, 3, 4}},
		{"short date", pgTypeDate, []byte{1, 2, 3}},
		{"short timestamp", pgTypeTimestamp, []byte{1, 2, 3}},
		{"short uuid", pgTypeUUID, make([]byte, 15)},
		{"empty jsonb", pgTypeJSONB, nil},
		{"unversioned jsonb", pgTypeJSONB, []byte{2, '{', '}'}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			value, ok := binaryPGValue(testCase.typ, testCase.data)
			if ok || value != nil {
				t.Fatalf("binaryPGValue(%s) = %#v, %v; want no value", testCase.typ, value, ok)
			}
		})
	}
	// A name the text-layout dispatcher does not know reports no codec either.
	if value, ok := textBinaryValue(pgTypeUUID, nil); ok || value != nil {
		t.Errorf("textBinaryValue(uuid) = %#v, %v; want no value", value, ok)
	}
}

// TestBinaryTemporalRangeGuards covers the day and microsecond bounds the
// temporal decoders reject before widening.
func TestBinaryTemporalRangeGuards(t *testing.T) {
	if _, ok := dateFromDays(maxTemporalDays + 1); ok {
		t.Error("dateFromDays accepted a day count beyond the bound")
	}
	if _, ok := dateFromDays(-maxTemporalDays - 1); ok {
		t.Error("dateFromDays accepted a negative day count beyond the bound")
	}
	// Three million days is inside the wire bound but past year 9999.
	if _, ok := dateFromDays(3_000_000); ok {
		t.Error("dateFromDays accepted a day inside the bound but outside the year range")
	}
	// A microsecond stamp near the bound carries the same widened day.
	if _, ok := timestampFromMicros(int64(3_000_000) * microsPerDay); ok {
		t.Error("timestampFromMicros accepted an instant outside the year range")
	}
}

// TestConnectionMetadataWithoutCatalog covers the nil-catalog guards of the
// metadata accessors: an unresolved identity is reported, never invented.
func TestConnectionMetadataWithoutCatalog(t *testing.T) {
	connection := &conn{}
	if info, ok := connection.typeMetadata(1); ok || info != (typeInfo{}) {
		t.Errorf("typeMetadata = %+v, %v; want nothing without a catalog", info, ok)
	}
	if labels := connection.typeLabels(); len(labels) != 0 {
		t.Errorf("typeLabels = %v, want an empty map", labels)
	}
}

// TestBinaryTimestampValueKeepsInstant proves the shared temporal decoder still
// reports the instant for a well-formed payload, so the guards above are the
// only reason a value is dropped.
func TestBinaryTimestampValueKeepsInstant(t *testing.T) {
	moment := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	value, ok := binaryTimestampValue(codecCovInt64(uint64(moment.Sub(pgEpoch).Microseconds())))
	if !ok || !value.(time.Time).Equal(moment) {
		t.Fatalf("binaryTimestampValue = %#v, %v; want %v", value, ok, moment)
	}
}
