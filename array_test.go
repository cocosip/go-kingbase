package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func TestArrayValueEncodesTextLiteral(t *testing.T) {
	one, two := int64(1), int64(2)
	cases := []struct {
		name  string
		value driver.Valuer
		want  driver.Value
	}{
		{"null", Array[int64]{}, nil},
		{"empty", Array[int64]{Valid: true}, "{}"},
		{"scalars", Array[int64]{Valid: true, Elements: []int64{one, two}}, `{"1","2"}`},
		{
			"quoting",
			Array[string]{Valid: true, Elements: []string{"a,b", `c"d`, "NULL", "", `a\b`}},
			`{"a,b","c\"d","NULL","","a\\b"}`,
		},
		{
			"null elements",
			Array[*int64]{Valid: true, Elements: []*int64{&one, nil, &two}},
			`{"1",NULL,"2"}`,
		},
		{
			"null-valuer elements",
			Array[sql.NullString]{
				Valid:    true,
				Elements: []sql.NullString{{String: "a", Valid: true}, {}, {String: "b", Valid: true}},
			},
			`{"a",NULL,"b"}`,
		},
		{
			"multidimensional",
			Array[int64]{
				Valid:      true,
				Dimensions: []ArrayDimension{{Length: 2, LowerBound: 1}, {Length: 3, LowerBound: 1}},
				Elements:   []int64{1, 2, 3, 4, 5, 6},
			},
			`{{"1","2","3"},{"4","5","6"}}`,
		},
		{
			"lower bounds",
			Array[int64]{
				Valid:      true,
				Dimensions: []ArrayDimension{{Length: 2, LowerBound: 2}},
				Elements:   []int64{10, 20},
			},
			`[2:3]={"10","20"}`,
		},
		{
			"delimiter",
			Array[string]{Valid: true, Delimiter: ';', Elements: []string{"a", "b"}},
			`{"a";"b"}`,
		},
		{
			"bytes",
			Array[[]byte]{Valid: true, Elements: [][]byte{{1, 2}}},
			`{"\\x0102"}`,
		},
		{
			"null bytes",
			Array[[]byte]{Valid: true, Elements: [][]byte{nil}},
			`{NULL}`,
		},
		{
			pgTypeTime,
			Array[time.Time]{Valid: true, Elements: []time.Time{time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)}},
			`{"2020-01-02 03:04:05Z"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := testCase.value.Value()
			if err != nil {
				t.Fatalf("Value: %v", err)
			}
			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("Value = %#v, want %#v", got, testCase.want)
			}
		})
	}
}

func TestArrayValueRejectsLossyShapes(t *testing.T) {
	cases := []struct {
		name  string
		value driver.Valuer
	}{
		{"count mismatch", Array[int64]{Valid: true, Dimensions: []ArrayDimension{{2, 1}, {2, 1}}, Elements: []int64{1, 2, 3}}},
		{"zero dimension", Array[int64]{Valid: true, Dimensions: []ArrayDimension{{0, 1}}}},
		{"negative dimension", Array[int64]{Valid: true, Dimensions: []ArrayDimension{{-1, 1}}}},
		{"too many dimensions", Array[int64]{
			Valid:      true,
			Dimensions: []ArrayDimension{{1, 1}, {1, 1}, {1, 1}, {1, 1}, {1, 1}, {1, 1}, {1, 1}},
			Elements:   []int64{1},
		}},
		{"unsupported element", Array[struct{}]{Valid: true, Elements: []struct{}{{}}}},
		{"invalid delimiter", Array[int64]{Valid: true, Delimiter: '{', Elements: []int64{1}}},
		{"inferred size cap", Array[int64]{Valid: true, Elements: make([]int64, maxArrayElements+1)}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := testCase.value.Value(); err == nil {
				t.Error("Value succeeded, want an error")
			}
		})
	}
}

func TestArrayScanParsesTextLiteral(t *testing.T) {
	var got Array[int64]
	if err := got.Scan(`{1,2,3}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	wantDimensions := []ArrayDimension{{Length: 3, LowerBound: 1}}
	if !got.Valid || !reflect.DeepEqual(got.Elements, []int64{1, 2, 3}) || !reflect.DeepEqual(got.Dimensions, wantDimensions) {
		t.Errorf("Array = %+v, want three int64 elements", got)
	}

	var empty Array[int64]
	if err := empty.Scan(`{}`); err != nil {
		t.Fatalf("Scan(empty): %v", err)
	}
	if !empty.Valid || len(empty.Elements) != 0 || len(empty.Dimensions) != 0 {
		t.Errorf("Array = %+v, want a valid empty array", empty)
	}

	var null Array[int64]
	if err := null.Scan(nil); err != nil {
		t.Fatalf("Scan(NULL): %v", err)
	}
	if null.Valid || null.Elements != nil {
		t.Errorf("Array = %+v, want SQL NULL", null)
	}

	var bytesSource Array[int64]
	if err := bytesSource.Scan([]byte(`{7}`)); err != nil {
		t.Fatalf("Scan(bytes): %v", err)
	}
	if !reflect.DeepEqual(bytesSource.Elements, []int64{7}) {
		t.Errorf("Elements = %#v, want [7]", bytesSource.Elements)
	}
}

func TestArrayScanQuotedElements(t *testing.T) {
	var got Array[string]
	if err := got.Scan(`{"a,b","c\"d","NULL","","a\\b"}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []string{"a,b", `c"d`, "NULL", "", `a\b`}
	if !reflect.DeepEqual(got.Elements, want) {
		t.Errorf("Elements = %#v, want %#v", got.Elements, want)
	}

	delimited := Array[string]{Delimiter: ';'}
	if err := delimited.Scan(`{"a";"b,c"}`); err != nil {
		t.Fatalf("Scan(semicolon): %v", err)
	}
	if !reflect.DeepEqual(delimited.Elements, []string{"a", "b,c"}) {
		t.Errorf("Elements = %#v, want a semicolon-delimited pair", delimited.Elements)
	}
}

func TestArrayScanNullElements(t *testing.T) {
	var got Array[*int64]
	if err := got.Scan(`{1,NULL,3}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got.Elements) != 3 || got.Elements[0] == nil || got.Elements[1] != nil || got.Elements[2] == nil {
		t.Errorf("Elements = %#v, want a value, NULL and a value", got.Elements)
	}
	if *got.Elements[0] != 1 || *got.Elements[2] != 3 {
		t.Errorf("Elements = %d/%d, want 1/3", *got.Elements[0], *got.Elements[2])
	}

	var scannerElements Array[sql.NullString]
	if err := scannerElements.Scan(`{a,NULL}`); err != nil {
		t.Fatalf("Scan(NullString): %v", err)
	}
	want := []sql.NullString{{String: "a", Valid: true}, {}}
	if !reflect.DeepEqual(scannerElements.Elements, want) {
		t.Errorf("Elements = %#v, want %#v", scannerElements.Elements, want)
	}

	var anyElements Array[any]
	if err := anyElements.Scan(`{1,NULL,t}`); err != nil {
		t.Fatalf("Scan(any): %v", err)
	}
	wantAny := []any{"1", nil, "t"}
	if !reflect.DeepEqual(anyElements.Elements, wantAny) {
		t.Errorf("Elements = %#v, want %#v", anyElements.Elements, wantAny)
	}
}

func TestArrayScanPreservesShape(t *testing.T) {
	var got Array[int64]
	if err := got.Scan(`{{1,2,3},{4,5,6}}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []ArrayDimension{{Length: 2, LowerBound: 1}, {Length: 3, LowerBound: 1}}
	if !reflect.DeepEqual(got.Dimensions, want) || !reflect.DeepEqual(got.Elements, []int64{1, 2, 3, 4, 5, 6}) {
		t.Errorf("Array = %+v, want a 2x3 shape", got)
	}

	var lowered Array[int64]
	if err := lowered.Scan(`[0:1]={10,20}`); err != nil {
		t.Fatalf("Scan(lower bounds): %v", err)
	}
	wantLowered := []ArrayDimension{{Length: 2, LowerBound: 0}}
	if !reflect.DeepEqual(lowered.Dimensions, wantLowered) {
		t.Errorf("Dimensions = %#v, want %#v", lowered.Dimensions, wantLowered)
	}

	var deep Array[int64]
	if err := deep.Scan(`{{{{{{1}}}}}}`); err != nil {
		t.Fatalf("Scan(six dimensions): %v", err)
	}
	wantDeep := []ArrayDimension{{1, 1}, {1, 1}, {1, 1}, {1, 1}, {1, 1}, {1, 1}}
	if !reflect.DeepEqual(deep.Dimensions, wantDeep) {
		t.Errorf("Dimensions = %#v, want six dimensions", deep.Dimensions)
	}
}

func TestArrayByteaElementsRoundTrip(t *testing.T) {
	var got Array[[]byte]
	if err := got.Scan(`{"\\x0102",NULL,""}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got.Elements) != 3 || !reflect.DeepEqual(got.Elements[0], []byte{1, 2}) ||
		got.Elements[1] != nil || len(got.Elements[2]) != 0 {
		t.Fatalf("Elements = %#v, want decoded bytes, NULL and empty bytea", got.Elements)
	}
	text, err := got.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	if text != `{"\\x0102",NULL,"\\x"}` {
		t.Errorf("Value = %q, want the bytea round trip", text)
	}
}

func TestArrayBareElementEscapes(t *testing.T) {
	var escaped Array[string]
	if err := escaped.Scan(`{a\,b,c\\d,N\ULL}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	wantEscaped := []string{"a,b", `c\d`, "NULL"}
	if !reflect.DeepEqual(escaped.Elements, wantEscaped) {
		t.Errorf("Elements = %#v, want %#v", escaped.Elements, wantEscaped)
	}

	var quoted Array[string]
	if err := quoted.Scan(`{"a\b"}`); err != nil {
		t.Fatalf("Scan(quoted): %v", err)
	}
	if !reflect.DeepEqual(quoted.Elements, []string{"ab"}) {
		t.Errorf("Elements = %#v, want PostgreSQL's escaped byte", quoted.Elements)
	}

	var spaces Array[string]
	if err := spaces.Scan("{\u00a0x,\u3000y}"); err != nil {
		t.Fatalf("Scan(unicode spaces): %v", err)
	}
	if !reflect.DeepEqual(spaces.Elements, []string{"\u00a0x", "\u3000y"}) {
		t.Errorf("Elements = %#v, want non-ASCII spaces preserved", spaces.Elements)
	}

	var trimmed Array[int64]
	if err := trimmed.Scan(`{ 1 , 2 }`); err != nil {
		t.Fatalf("Scan(ASCII spaces): %v", err)
	}
	if !reflect.DeepEqual(trimmed.Elements, []int64{1, 2}) {
		t.Errorf("Elements = %#v, want ASCII whitespace trimmed", trimmed.Elements)
	}
}

func TestArrayScanTemporalElements(t *testing.T) {
	var got Array[time.Time]
	if err := got.Scan(`{"2020-01-02 03:04:05"}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if len(got.Elements) != 1 || !got.Elements[0].Equal(want) {
		t.Errorf("Elements = %v, want %v", got.Elements, want)
	}
}

// TestArrayScanTemporalRejectsOutOfRangeYear keeps the element parser on the
// same 1..9999 year policy as the scalar timestamp decoder.
func TestArrayScanTemporalRejectsOutOfRangeYear(t *testing.T) {
	for _, source := range []string{
		`{"0000-01-01 00:00:00"}`,
		`{"9999-12-31 23:59:59-05"}`,
	} {
		var got Array[time.Time]
		if err := got.Scan(source); err == nil {
			t.Errorf("Scan(%q) = %v, want an out-of-range year rejection", source, got.Elements)
		}
	}
}

// TestArrayScanTemporalElementOffsets proves an offset-bearing temporal element
// is decoded as the instant it names, matching the scalar timestamptz path, and
// that a historical sub-minute offset survives instead of being truncated to
// whole minutes. Reading the wall clock as UTC shifted each element by the
// session's own offset, and the Z07 layout dropped the seconds of a historical
// zone such as Monrovia's -00:44:30.
func TestArrayScanTemporalElementOffsets(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		source string
		want   time.Time
	}{
		{"utc", `{"2020-01-02 03:04:05+00"}`, time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)},
		{"positive offset", `{"2020-01-02 03:04:05+05:30"}`, time.Date(2020, 1, 1, 21, 34, 5, 0, time.UTC)},
		{"negative offset", `{"2020-01-02 03:04:05-08:00"}`, time.Date(2020, 1, 2, 11, 4, 5, 0, time.UTC)},
		{"historical seconds", `{"1900-01-02 03:04:05-00:44:30"}`, time.Date(1900, 1, 2, 3, 48, 35, 0, time.UTC)},
		{"historical positive", `{"1900-01-02 03:04:05+00:19:32"}`, time.Date(1900, 1, 2, 2, 44, 33, 0, time.UTC)},
		{"fractional", `{"2020-01-02 03:04:05.5+05:30"}`, time.Date(2020, 1, 1, 21, 34, 5, 500_000_000, time.UTC)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var got Array[time.Time]
			if err := got.Scan(testCase.source); err != nil {
				t.Fatalf("Scan(%q): %v", testCase.source, err)
			}
			if len(got.Elements) != 1 {
				t.Fatalf("Elements = %v, want one element", got.Elements)
			}
			if !got.Elements[0].Equal(testCase.want) {
				t.Errorf("element = %s, want %s", got.Elements[0].UTC(), testCase.want)
			}
			// The scalar path is the contract; both must name the same instant.
			text := testCase.source[2 : len(testCase.source)-2]
			if scalar, ok := decodeTimestamptz(text, timestamptzLayouts, time.UTC); ok {
				if delta := got.Elements[0].Sub(scalar); delta != 0 {
					t.Errorf("array and scalar paths disagree by %v", delta)
				}
			}
		})
	}
}

func TestArrayScanRejectsMalformedInput(t *testing.T) {
	cases := []struct {
		name   string
		source string
	}{
		{"ragged", `{{1,2},{3}}`},
		{"mixed nesting", `{1,{2}}`},
		{"trailing delimiter", `{1,}`},
		{"empty bare element", `{,}`},
		{"unterminated quote", `{"a}`},
		{"unterminated brace", `{1,2`},
		{"declared mismatch", `[1:3]={1,2}`},
		{"dimensions without body", `[1:2]`},
		{"trailing data", `{1}extra`},
		{"empty dimension", `{{},{}}`},
		{"too deep", strings.Repeat(`{`, 7) + strings.Repeat(`}`, 7)},
		{"binary layout", "\x00\x00\x00\x01"},
		{"wrong delimiter", `{"a";"b"}`},
		{"trailing backslash", `{a\}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var got Array[int64]
			if err := got.Scan(testCase.source); err == nil {
				t.Errorf("Scan(%q) succeeded, want an error", testCase.source)
			}
		})
	}
	t.Run("null element into scalar", func(t *testing.T) {
		var got Array[int64]
		if err := got.Scan(`{1,NULL}`); err == nil {
			t.Error("Scan succeeded, want a NULL conversion error")
		}
	})
	t.Run("invalid integer", func(t *testing.T) {
		var got Array[int64]
		if err := got.Scan(`{x}`); err == nil {
			t.Error("Scan succeeded, want an integer conversion error")
		}
	})
	t.Run("state unchanged on error", func(t *testing.T) {
		got := Array[int64]{Valid: true, Elements: []int64{9}}
		if err := got.Scan(`{1,oops}`); err == nil {
			t.Fatal("Scan succeeded, want a conversion error")
		}
		if !got.Valid || !reflect.DeepEqual(got.Elements, []int64{9}) {
			t.Errorf("Array = %+v, want the previous value preserved", got)
		}
	})
	t.Run("invalid boolean", func(t *testing.T) {
		var got Array[bool]
		if err := got.Scan(`{maybe}`); err == nil {
			t.Error("Scan succeeded, want a boolean conversion error")
		}
	})
	t.Run("unsupported element type", func(t *testing.T) {
		var got Array[struct{}]
		if err := got.Scan(`{1}`); err == nil {
			t.Error("Scan succeeded, want an unsupported element error")
		}
	})
	t.Run("invalid delimiter", func(t *testing.T) {
		got := Array[int64]{Delimiter: '{'}
		if err := got.Scan(`{1}`); err == nil {
			t.Error("Scan succeeded, want an invalid delimiter error")
		}
	})
}

func TestArrayRoundTripPreservesShape(t *testing.T) {
	original := Array[int64]{
		Valid:      true,
		Delimiter:  ';',
		Dimensions: []ArrayDimension{{Length: 2, LowerBound: 2}, {Length: 3, LowerBound: 0}},
		Elements:   []int64{1, 2, 3, 4, 5, 6},
	}
	text, err := original.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	var scanned Array[int64]
	scanned.Delimiter = original.Delimiter
	if err := scanned.Scan(text); err != nil {
		t.Fatalf("Scan(%q): %v", text, err)
	}
	if !scanned.Valid || !reflect.DeepEqual(scanned.Dimensions, original.Dimensions) ||
		!reflect.DeepEqual(scanned.Elements, original.Elements) {
		t.Errorf("round trip = %+v, want %+v", scanned, original)
	}
}

// TestArrayPreparedResultFormatContract pins the prepared-statement result
// contract for arrays. An array has no verified binary decoder, so the driver
// never asks for one: even a server that answers with a binary payload is
// rejected with a named error instead of being misparsed, and the documented
// text option scans normally.
func TestArrayPreparedResultFormatContract(t *testing.T) {
	binaryPayload := []byte{
		0, 0, 0, 1, // one dimension
		0, 0, 0, 0, // no NULLs
		0, 0, 0, 23, // int4 elements
		0, 0, 0, 2, 0, 0, 0, 1, // two elements, lower bound 1
		0, 0, 0, 4, 0, 0, 0, 1,
		0, 0, 0, 4, 0, 0, 0, 2,
	}
	cases := []struct {
		name       string
		config     string
		format     int16
		payload    []byte
		wantErr    string
		wantBinary bool
	}{
		{"binary payload rejected", "", 1, binaryPayload, "binary array values", false},
		{"text option", "disable_prepared_binary_result=true", 0, []byte(`{1,2}`), "", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var statementName string
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				servePreparedArrayResult(peer, &statementName, testCase.format, testCase.payload, testCase.wantBinary)
			})

			db := sql.OpenDB(&Connector{cfg: peerConfig(t, srv, testCase.config)})
			ctx := context.Background()
			statement, err := db.PrepareContext(ctx, "SELECT $1")
			if err != nil {
				t.Fatalf("PrepareContext: %v", err)
			}
			var got Array[int64]
			err = statement.QueryRowContext(ctx, Array[int64]{Valid: true, Elements: []int64{1, 2}}).Scan(&got)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("Scan error = %v, want %q", err, testCase.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Scan: %v", err)
			} else if !reflect.DeepEqual(got.Elements, []int64{1, 2}) {
				t.Errorf("Elements = %#v, want [1 2]", got.Elements)
			}
			if err := statement.Close(); err != nil {
				t.Errorf("statement.Close: %v", err)
			}
			if err := db.Close(); err != nil {
				t.Errorf("db.Close: %v", err)
			}
		})
	}
}

// servePreparedArrayResult scripts one prepared array select, its configured
// result format, the statement Close and the final Terminate.
func servePreparedArrayResult(peer *testpeer.Conn, statementName *string, format int16, payload []byte, wantBinary bool) {
	if !startupOK(peer) {
		return
	}
	parsePayload, ok := expectMessage(peer, wire.MsgParse)
	if !ok {
		return
	}
	name, statement, _, err := wire.DecodeParse(parsePayload)
	*statementName = name
	if err != nil || statement != "SELECT $1" {
		peer.Errorf("Parse = %q err %v, want SELECT $1", statement, err)
		return
	}
	if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
		return
	}
	if _, ok := expectMessage(peer, wire.MsgSync); !ok {
		return
	}
	_ = peer.WriteMessage(wire.MsgParseComplete, nil)
	_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{1007}))
	_ = peer.WriteMessage(wire.MsgNoData, nil)
	_ = peer.ReadyForQuery(wire.StatusIdle)

	bindPayload, ok := expectMessage(peer, wire.MsgBind)
	if !ok {
		return
	}
	_, bound, paramFormats, params, resultFormats, err := wire.DecodeBind(bindPayload)
	if err != nil || bound != name || len(paramFormats) != 0 ||
		len(params) != 1 || string(params[0]) != `{"1","2"}` {
		peer.Errorf("Bind = %q/%q formats %v params %q err %v", bound, name, paramFormats, params, err)
		return
	}
	// An array column has no verified binary decoder, so the driver must ask for
	// text regardless of the option; asking for binary would return bytes the
	// scanner cannot read.
	if wantBinary {
		if len(resultFormats) != 1 || resultFormats[0] != 1 {
			peer.Errorf("Bind result formats = %v, want binary", resultFormats)
			return
		}
	} else if len(resultFormats) != 0 {
		peer.Errorf("Bind result formats = %v, want text", resultFormats)
		return
	}
	if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
		return
	}
	if _, ok := expectMessage(peer, wire.MsgExecute); !ok {
		return
	}
	if _, ok := expectMessage(peer, wire.MsgSync); !ok {
		return
	}
	_ = peer.WriteMessage(wire.MsgBindComplete, nil)
	_ = peer.RowDescription([]wire.ColumnDescription{
		{Name: "values", TypeOID: 1007, TypeLen: -1, TypeMod: -1, Format: format},
	})
	_ = peer.DataRow([][]byte{payload})
	_ = peer.CommandComplete("SELECT 1")
	_ = peer.ReadyForQuery(wire.StatusIdle)

	closePayload, ok := expectMessage(peer, wire.MsgClose)
	if !ok {
		return
	}
	kind, closed, err := wire.DecodeClose(closePayload)
	if err != nil || kind != 'S' || closed != name {
		peer.Errorf("Close = %q/%q err %v", kind, closed, err)
		return
	}
	if _, ok := expectMessage(peer, wire.MsgSync); !ok {
		return
	}
	_ = peer.WriteMessage(wire.MsgCloseComplete, nil)
	_ = peer.ReadyForQuery(wire.StatusIdle)
	waitTerminate(peer)
}

// TestArrayThroughDatabaseSQL pins the Valuer/Scanner path: database/sql
// converts the argument once, the Bind carries a text array literal, and the
// opaque array result scans through Array while metadata stays honest.
func TestArrayThroughDatabaseSQL(t *testing.T) {
	const wantParam = `{"1","2"}`
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		parsePayload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, statement, _, err := wire.DecodeParse(parsePayload)
		if err != nil || statement != "SELECT $1" {
			peer.Errorf("Parse = %q err %v, want SELECT $1", statement, err)
			return
		}
		bindPayload, ok := expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, formats, params, resultFormats, err := wire.DecodeBind(bindPayload)
		if err != nil || len(formats) != 0 || len(resultFormats) != 0 {
			peer.Errorf("Bind formats = %v/%v err %v, want text", formats, resultFormats, err)
			return
		}
		if len(params) != 1 || string(params[0]) != wantParam {
			peer.Errorf("Bind parameters = %q, want %q", params, wantParam)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgExecute); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "values", TypeOID: 70010, TypeLen: -1, TypeMod: -1, Format: 0},
		})
		_ = peer.DataRow([][]byte{[]byte(`{1,2}`)})
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	db := sql.OpenDB(&Connector{cfg: peerConfig(t, srv, "")})
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(context.Background(), "SELECT $1", Array[int64]{Valid: true, Elements: []int64{1, 2}})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer func() { _ = rows.Close() }()
	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	if name := columnTypes[0].DatabaseTypeName(); name != "_INT4" {
		t.Errorf("DatabaseTypeName = %q, want _INT4", name)
	}
	var got Array[int64]
	if !rows.Next() {
		t.Fatalf("Next: %v", rows.Err())
	}
	if err := rows.Scan(&got); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !reflect.DeepEqual(got.Elements, []int64{1, 2}) {
		t.Errorf("scanned elements = %#v, want [1 2]", got.Elements)
	}
}

// TestArrayValueEncodesScalarKinds covers the scalar element kinds
// database/sql's converter hands the array encoder.
func TestArrayValueEncodesScalarKinds(t *testing.T) {
	cases := []struct {
		name  string
		value driver.Valuer
		want  driver.Value
	}{
		{"floats", Array[float64]{Valid: true, Elements: []float64{1.5, -0.25}}, `{"1.5","-0.25"}`},
		{"booleans", Array[bool]{Valid: true, Elements: []bool{true, false}}, `{"true","false"}`},
		{"uint64 high", Array[uint64]{Valid: true, Elements: []uint64{^uint64(0)}}, `{"18446744073709551615"}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := testCase.value.Value()
			if err != nil {
				t.Fatalf("Value: %v", err)
			}
			if got != testCase.want {
				t.Errorf("Value = %#v, want %#v", got, testCase.want)
			}
		})
	}
}

// TestArrayValueRejectsDimensionBounds covers the declared-shape guards: the
// element cap, the lower-bound range and an upper bound that overflows it.
func TestArrayValueRejectsDimensionBounds(t *testing.T) {
	cases := []struct {
		name  string
		value driver.Valuer
	}{
		{
			"element cap",
			Array[int64]{Valid: true, Dimensions: []ArrayDimension{{maxArrayElements, 1}, {2, 1}}, Elements: []int64{1}},
		},
		{
			"lower bound underflow",
			Array[int64]{Valid: true, Dimensions: []ArrayDimension{{1, minArrayLowerBound - 1}}, Elements: []int64{1}},
		},
		{
			"lower bound overflow",
			Array[int64]{Valid: true, Dimensions: []ArrayDimension{{1, maxArrayLowerBound + 1}}, Elements: []int64{1}},
		},
		{
			"upper bound overflow",
			Array[int64]{Valid: true, Dimensions: []ArrayDimension{{2, maxArrayLowerBound}}, Elements: []int64{1, 2}},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := testCase.value.Value(); err == nil {
				t.Error("Value succeeded, want a dimension error")
			}
		})
	}
}

// TestArrayValueReportsNestedElementError proves an element error raised one
// level down is propagated out of the recursive writer.
func TestArrayValueReportsNestedElementError(t *testing.T) {
	value := Array[struct{}]{
		Valid:      true,
		Dimensions: []ArrayDimension{{1, 1}, {1, 1}},
		Elements:   []struct{}{{}},
	}
	if _, err := value.Value(); err == nil {
		t.Error("Value succeeded, want an unsupported element error from the nested level")
	}
}

// TestArrayScanRejectsUnsupportedSource covers the source-type guard.
func TestArrayScanRejectsUnsupportedSource(t *testing.T) {
	var got Array[int64]
	if err := got.Scan(42); err == nil || !strings.Contains(err.Error(), "cannot scan") {
		t.Fatalf("Scan(int) = %v, want a source type error", err)
	}
}

// TestArrayScanRejectsBlankText covers the whitespace-only text guard.
func TestArrayScanRejectsBlankText(t *testing.T) {
	for _, source := range []string{"", " \t\r\n"} {
		var got Array[int64]
		if err := got.Scan(source); err == nil {
			t.Errorf("Scan(%q) succeeded, want an empty array error", source)
		}
	}
}

// TestArrayScanPointerScannerElements proves a pointer element type whose
// pointer implements sql.Scanner is scanned directly instead of being
// dereferenced into a plain struct.
func TestArrayScanPointerScannerElements(t *testing.T) {
	var got Array[*sql.NullString]
	if err := got.Scan(`{a,NULL}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(got.Elements) != 2 || got.Elements[0] == nil || got.Elements[1] != nil {
		t.Fatalf("Elements = %v, want a scanned pointer and NULL", got.Elements)
	}
	want := sql.NullString{String: "a", Valid: true}
	if *got.Elements[0] != want {
		t.Errorf("element = %+v, want %+v", *got.Elements[0], want)
	}
}

// TestArrayScanNumericElements covers the unsigned and float element kinds and
// their conversion errors.
func TestArrayScanNumericElements(t *testing.T) {
	var unsigned Array[uint64]
	if err := unsigned.Scan(`{1,18446744073709551615}`); err != nil {
		t.Fatalf("Scan(uint64): %v", err)
	}
	wantUnsigned := []uint64{1, 1<<64 - 1}
	if !reflect.DeepEqual(unsigned.Elements, wantUnsigned) {
		t.Errorf("uint64 elements = %#v, want %#v", unsigned.Elements, wantUnsigned)
	}

	var floats Array[float32]
	if err := floats.Scan(`{1.5,-2}`); err != nil {
		t.Fatalf("Scan(float32): %v", err)
	}
	wantFloats := []float32{1.5, -2}
	if !reflect.DeepEqual(floats.Elements, wantFloats) {
		t.Errorf("float32 elements = %#v, want %#v", floats.Elements, wantFloats)
	}

	var booleans Array[bool]
	if err := booleans.Scan(`{t,no}`); err != nil {
		t.Fatalf("Scan(bool): %v", err)
	}
	if !reflect.DeepEqual(booleans.Elements, []bool{true, false}) {
		t.Errorf("bool elements = %#v, want [true false]", booleans.Elements)
	}

	for _, testCase := range []struct {
		name string
		scan func() error
	}{
		{"negative uint", func() error { var a Array[uint64]; return a.Scan(`{-1}`) }},
		{"malformed float", func() error { var a Array[float64]; return a.Scan(`{x}`) }},
	} {
		if err := testCase.scan(); err == nil {
			t.Errorf("%s: Scan succeeded, want a conversion error", testCase.name)
		}
	}
}

// TestArrayScanRejectsUnrepresentableElements covers the remaining element
// kinds a typed array cannot represent.
func TestArrayScanRejectsUnrepresentableElements(t *testing.T) {
	cases := []struct {
		name string
		scan func() error
		want string
	}{
		{"non-empty interface", func() error { var a Array[fmt.Stringer]; return a.Scan(`{a}`) }, "cannot be represented"},
		{"complex kind", func() error { var a Array[complex128]; return a.Scan(`{1}`) }, "unsupported array element type"},
		{"non-byte slice", func() error { var a Array[[]string]; return a.Scan(`{a}`) }, "unsupported array element type"},
		{"malformed bytea", func() error { var a Array[[]byte]; return a.Scan(`{"\\xzz"}`) }, "cannot decode"},
		{"malformed time", func() error { var a Array[time.Time]; return a.Scan(`{nope}`) }, "invalid time element"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := testCase.scan()
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("Scan error = %v, want %q", err, testCase.want)
			}
		})
	}
}

// TestArrayScanRejectsMalformedDimensions covers every dimension-decoration
// error the parser names.
func TestArrayScanRejectsMalformedDimensions(t *testing.T) {
	cases := []string{
		`[a:1]={1}`,
		`[1:a]={1}`,
		`[1]={1}`,
		`[1:2={1}`,
		`[0:-1]={1}`,
		`[-:1]={1}`,
		`[99999999999:1]={1}`,
		`[-1000000:1000000]={1}`,
		`[1:1]=x`,
		`[1:1]={}`,
		`[1:1]={{1}}`,
		`[1:1][1:1][1:1][1:1][1:1][1:1][1:1]={1}`,
	}
	for _, source := range cases {
		var got Array[int64]
		if err := got.Scan(source); err == nil {
			t.Errorf("Scan(%q) succeeded, want a dimension error", source)
		}
	}
}

// TestArrayScanRejectsTrailingBackslash covers the unterminated escape in a
// bare element and in a quoted element.
func TestArrayScanRejectsTrailingBackslash(t *testing.T) {
	for _, source := range []string{`{a\`, `{"a\`} {
		var got Array[string]
		if err := got.Scan(source); err == nil {
			t.Errorf("Scan(%q) succeeded, want a trailing backslash error", source)
		}
	}
}

// TestArrayBareEscapedSpaceIsElementData proves an escaped trailing space is
// element data, not trimming padding, so it survives the bare-element reader.
func TestArrayBareEscapedSpaceIsElementData(t *testing.T) {
	var got Array[string]
	if err := got.Scan(`{a\ ,b}`); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []string{"a ", "b"}
	if !reflect.DeepEqual(got.Elements, want) {
		t.Errorf("Elements = %#v, want %#v", got.Elements, want)
	}
}
