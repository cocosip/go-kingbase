package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func TestOutArgumentInputAndAssignment(t *testing.T) {
	value := int64(2)
	out, err := newOutArgument(sql.Out{Dest: &value, In: true})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	if out.input != int64(2) || out.dest.Kind() != reflect.Int64 {
		t.Errorf("INOUT argument = %#v, want input 2 and int64 dest", out)
	}
	out, err = newOutArgument(sql.Out{Dest: &value})
	if err != nil {
		t.Fatalf("OUT argument: %v", err)
	}
	if out.input != nil {
		t.Errorf("OUT input = %v, want nil", out.input)
	}
	for name, destination := range map[string]any{
		"nil destination":    (*int64)(nil),
		"non-pointer":        int64(0),
		"unsupported struct": &struct{}{},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := newOutArgument(sql.Out{Dest: destination}); err == nil {
				t.Error("newOutArgument accepted an invalid destination")
			}
		})
	}

	if err := assignOutValue(reflect.ValueOf(&value).Elem(), int64(7)); err != nil || value != 7 {
		t.Errorf("int assignment = %d, %v, want 7", value, err)
	}
	var text string
	if err := assignOutValue(reflect.ValueOf(&text).Elem(), []byte("hello")); err != nil || text != "hello" {
		t.Errorf("text assignment = %q, %v", text, err)
	}
	var nullable sql.NullInt64
	if err := assignOutValue(reflect.ValueOf(&nullable).Elem(), nil); err != nil || nullable.Valid {
		t.Errorf("NULL assignment = %#v, %v, want invalid", nullable, err)
	}
	if err := assignOutValue(reflect.ValueOf(new(struct{})).Elem(), int64(1)); err == nil {
		t.Error("assignOutValue accepted a struct destination")
	}
}

func TestExecRoutineWithOutputsRejectsNonCall(t *testing.T) {
	c := &conn{mode: ModePG}
	var value int64
	out, err := newOutArgument(sql.Out{Dest: &value})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	if _, err := c.execRoutineWithOutputs(context.Background(), "SELECT 1", nil, []outArgument{out}); err == nil {
		t.Error("execRoutineWithOutputs accepted a non-CALL statement")
	}
}

func TestExecRoutineWithOutputsAssignsTestpeerRow(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		parsePayload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, statement, _, err := wire.DecodeParse(parsePayload)
		if err != nil || statement != "CALL p($1)" {
			peer.Errorf("Parse = %q, err %v", statement, err)
			return
		}
		bindPayload, ok := expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(bindPayload)
		if err != nil || len(params) != 1 || params[0] != nil {
			peer.Errorf("Bind params = %v, err %v, want one NULL", params, err)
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
		if err := peer.RowDescription([]wire.ColumnDescription{
			{Name: "b", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
		}); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{[]byte("3")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("CALL"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		waitTerminate(peer)
	})
	db := sql.OpenDB(newConnector(peerConfig(t, srv, "")))
	defer func() { _ = db.Close() }()
	value := int64(0)
	if _, err := db.ExecContext(context.Background(), "CALL p($1)", sql.Out{Dest: &value}); err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if value != 3 {
		t.Errorf("output = %d, want 3", value)
	}
}

func TestAssignOutValueTinyintRanges(t *testing.T) {
	var signed int8
	if err := assignOutValue(reflect.ValueOf(&signed).Elem(), int64(127)); err != nil || signed != 127 {
		t.Errorf("int8 127 = %d, %v", signed, err)
	}
	if err := assignOutValue(reflect.ValueOf(&signed).Elem(), int64(128)); err == nil {
		t.Error("int8 accepted 128")
	}
	if err := assignOutValue(reflect.ValueOf(&signed).Elem(), int64(-128)); err != nil || signed != -128 {
		t.Errorf("int8 -128 = %d, %v", signed, err)
	}
	if err := assignOutValue(reflect.ValueOf(&signed).Elem(), int64(-129)); err == nil {
		t.Error("int8 accepted -129")
	}
	var unsigned uint8
	if err := assignOutValue(reflect.ValueOf(&unsigned).Elem(), int64(255)); err != nil || unsigned != 255 {
		t.Errorf("uint8 255 = %d, %v", unsigned, err)
	}
	if err := assignOutValue(reflect.ValueOf(&unsigned).Elem(), int64(256)); err == nil {
		t.Error("uint8 accepted 256")
	}
	if err := assignOutValue(reflect.ValueOf(&unsigned).Elem(), int64(-1)); err == nil {
		t.Error("uint8 accepted -1")
	}
	var nullable sql.NullInt64
	if err := assignOutValue(reflect.ValueOf(&nullable).Elem(), nil); err != nil || nullable.Valid {
		t.Errorf("tinyint NULL = %#v, %v", nullable, err)
	}
	if err := assignOutValue(reflect.ValueOf(&nullable).Elem(), int64(127)); err != nil ||
		!nullable.Valid || nullable.Int64 != 127 {
		t.Errorf("tinyint scanner = %#v, %v", nullable, err)
	}
}

// TestRoutineOutputsModeGate pins which profiles can deliver sql.Out values and
// the explicit SQLServer-mode error instead of a silent empty assignment.
func TestRoutineOutputsModeGate(t *testing.T) {
	for _, mode := range []CompatibilityMode{ModePG, ModeOracle, ModeMySQL} {
		if !routineOutputsSupported(mode) {
			t.Errorf("%s does not support routine outputs", mode)
		}
	}
	for _, mode := range []CompatibilityMode{ModeAuto, ModeSQLServer} {
		if routineOutputsSupported(mode) {
			t.Errorf("%s must not claim routine outputs", mode)
		}
	}
	var value int64 = 2
	out, err := newOutArgument(sql.Out{Dest: &value, In: true})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	physical := &conn{mode: ModeSQLServer}
	_, err = physical.execRoutineWithOutputs(context.Background(), "CALL p($1, $2)", nil, []outArgument{out})
	if err == nil || !strings.Contains(err.Error(), "no output row for a parameterized CALL") {
		t.Fatalf("SQLServer error = %v, want the parameterized-CALL limitation", err)
	}
	prepared := &stmt{conn: physical, query: "CALL p($1, $2)"}
	if _, err := prepared.execRoutineWithOutputs(context.Background(), nil, []outArgument{out}); err == nil ||
		!strings.Contains(err.Error(), "no output row for a parameterized CALL") {
		t.Fatalf("prepared SQLServer error = %v, want the parameterized-CALL limitation", err)
	}
}

// routineCovOutArgument builds one OUT argument over a fresh int64 destination.
func routineCovOutArgument(t *testing.T) outArgument {
	t.Helper()
	value := int64(0)
	out, err := newOutArgument(sql.Out{Dest: &value})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	return out
}

func TestNewOutArgumentRejectsNilAndUnconvertibleInput(t *testing.T) {
	if _, err := newOutArgument(sql.Out{}); err == nil || !strings.Contains(err.Error(), "Dest is nil") {
		t.Errorf("newOutArgument(nil Dest) error = %v, want a nil-destination rejection", err)
	}
	var fn func()
	if _, err := newOutArgument(sql.Out{Dest: &fn, In: true}); err == nil ||
		!strings.Contains(err.Error(), "sql.Out input") {
		t.Errorf("newOutArgument(unconvertible input) error = %v, want an input conversion failure", err)
	}
}

// TestOutDestinationSupportedVariants covers the destination kinds the OUT
// gate accepts before execution: sql.Scanner, time.Time, []byte and a named
// []byte alias, while other slices and plain structs stay rejected.
func TestOutDestinationSupportedVariants(t *testing.T) {
	var nullable sql.NullString
	cases := []struct {
		name string
		dest any
		want bool
	}{
		{"scanner", &nullable, true},
		{"time", new(time.Time), true},
		{"bytes", new([]byte), true},
		{"named bytes", new(routineCovBlob), true},
		{"int slice", new([]int), false},
		{"struct", new(struct{ X int }), false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := outDestinationSupported(reflect.ValueOf(testCase.dest).Elem()); got != testCase.want {
				t.Fatalf("outDestinationSupported(%T) = %t, want %t", testCase.dest, got, testCase.want)
			}
			_, err := newOutArgument(sql.Out{Dest: testCase.dest})
			if testCase.want && err != nil {
				t.Fatalf("newOutArgument(%T): %v", testCase.dest, err)
			}
			if !testCase.want && err == nil {
				t.Fatalf("newOutArgument(%T) accepted an unsupported destination", testCase.dest)
			}
		})
	}
}

type routineCovByte uint8

type routineCovBlob []routineCovByte

type routineCovText string

type routineCovFloat float64

type routineCovFlag bool

func TestAssignOutValueRejectsMismatchedKinds(t *testing.T) {
	cases := []struct {
		name    string
		dest    any
		value   driver.Value
		wantErr bool
	}{
		{"NULL to non-scanner", new(int64), nil, true},
		{"int to string", new(string), int64(1), true},
		{"float to int", new(int64), float64(1), true},
		{"int to float", new(float64), int64(1), true},
		{"float32 overflow", new(float32), float64(1e40), true},
		{"int to bool", new(bool), int64(1), true},
		{"string to bytes", new([]byte), "x", true},
		{"bytes to ints", new([]int), []byte{1}, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := assignOutValue(reflect.ValueOf(testCase.dest).Elem(), testCase.value)
			if testCase.wantErr != (err != nil) {
				t.Fatalf("assignOutValue error = %v, wantErr %t", err, testCase.wantErr)
			}
		})
	}

	var number float64
	if err := assignOutValue(reflect.ValueOf(&number).Elem(), float64(1.5)); err != nil || number != 1.5 {
		t.Errorf("float assignment = %v, %v, want 1.5", number, err)
	}
	var flag bool
	if err := assignOutValue(reflect.ValueOf(&flag).Elem(), true); err != nil || !flag {
		t.Errorf("bool assignment = %t, %v, want true", flag, err)
	}
	var bytes []byte
	if err := assignOutValue(reflect.ValueOf(&bytes).Elem(), []byte("ok")); err != nil || string(bytes) != "ok" {
		t.Errorf("byte-slice assignment = %q, %v, want ok", bytes, err)
	}
	// A named byte-slice type is not assignable from []byte, so it exercises the
	// dedicated SetBytes branch.
	var named routineCovBlob
	if err := assignOutValue(reflect.ValueOf(&named).Elem(), []byte("ok")); err != nil || string(named) != "ok" {
		t.Errorf("named byte-slice assignment = %q, %v, want ok", named, err)
	}
	// Named scalar types are not assignable from the predeclared types, so they
	// exercise the kind-specific setters.
	var text routineCovText
	if err := assignOutValue(reflect.ValueOf(&text).Elem(), "ok"); err != nil || string(text) != "ok" {
		t.Errorf("named string assignment = %q, %v, want ok", text, err)
	}
	var namedFloat routineCovFloat
	if err := assignOutValue(reflect.ValueOf(&namedFloat).Elem(), float64(1.5)); err != nil || float64(namedFloat) != 1.5 {
		t.Errorf("named float assignment = %v, %v, want 1.5", namedFloat, err)
	}
	var namedFlag routineCovFlag
	if err := assignOutValue(reflect.ValueOf(&namedFlag).Elem(), true); err != nil || !bool(namedFlag) {
		t.Errorf("named bool assignment = %t, %v, want true", namedFlag, err)
	}
}

func TestAssignRoutineRowsBranches(t *testing.T) {
	output := routineCovOutArgument(t)
	cases := []struct {
		name    string
		rows    *routineCovRows
		outputs []outArgument
		wantErr string
	}{
		{
			name:    "count mismatch",
			rows:    &routineCovRows{columns: []string{"a", "b"}},
			outputs: []outArgument{output},
			wantErr: "CALL returned 2 output values for 1 sql.Out arguments",
		},
		{
			name:    "no row",
			rows:    &routineCovRows{columns: []string{"a"}},
			outputs: []outArgument{output},
			wantErr: "CALL returned no output row",
		},
		{
			name:    "row read error",
			rows:    &routineCovRows{columns: []string{"a"}, errAt: 0, err: errors.New("boom")},
			outputs: []outArgument{output},
			wantErr: "boom",
		},
		{
			name:    "more than one row",
			rows:    &routineCovRows{columns: []string{"a"}, rows: [][]driver.Value{{int64(1)}, {int64(2)}}},
			outputs: []outArgument{output},
			wantErr: "CALL returned more than one output row",
		},
		{
			name:    "second row read error",
			rows:    &routineCovRows{columns: []string{"a"}, rows: [][]driver.Value{{int64(1)}}, errAt: 1, err: errors.New("boom")},
			outputs: []outArgument{output},
			wantErr: "boom",
		},
		{
			name:    "close error",
			rows:    &routineCovRows{columns: []string{"a"}, rows: [][]driver.Value{{int64(1)}}, closeErr: errors.New("close boom")},
			outputs: []outArgument{output},
			wantErr: "close boom",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := assignRoutineRows(testCase.rows, testCase.outputs)
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("assignRoutineRows error = %v, want %q", err, testCase.wantErr)
			}
		})
	}

	var assignErrDest struct{}
	if _, err := newOutArgument(sql.Out{Dest: &assignErrDest}); err == nil ||
		!strings.Contains(err.Error(), "not supported") {
		t.Errorf("newOutArgument(struct Dest) error = %v, want an unsupported destination rejection", err)
	}
	badOut := outArgument{dest: reflect.ValueOf(&assignErrDest).Elem()}
	if _, err := assignRoutineRows(
		&routineCovRows{columns: []string{"a"}, rows: [][]driver.Value{{int64(1)}}},
		[]outArgument{badOut}); err == nil || !strings.Contains(err.Error(), "assign sql.Out argument 1") {
		t.Errorf("assignRoutineRows assignment error = %v, want an argument assignment failure", err)
	}

	value := int64(0)
	goodOut, err := newOutArgument(sql.Out{Dest: &value})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	result, err := assignRoutineRows(
		&routineCovRows{columns: []string{"a"}, rows: [][]driver.Value{{int64(4)}}},
		[]outArgument{goodOut})
	if err != nil || value != 4 {
		t.Fatalf("assignRoutineRows = %v, %v, want output 4", value, err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != -1 {
		t.Errorf("RowsAffected = %d, %v, want -1", affected, err)
	}
}

func TestStmtExecRoutineWithOutputsBranches(t *testing.T) {
	output := routineCovOutArgument(t)
	physical := &conn{mode: ModePG}
	if _, err := physical.execRoutineWithOutputs(context.Background(), "CALL p($1)", nil, []outArgument{output}); err == nil {
		t.Fatal("execRoutineWithOutputs accepted a CALL with an unbound parameter")
	}
	prepared := &stmt{conn: &conn{mode: ModePG}, query: "SELECT 1"}
	if _, err := prepared.execRoutineWithOutputs(context.Background(), nil, []outArgument{output}); err == nil ||
		!strings.Contains(err.Error(), "requires a CALL") {
		t.Fatalf("non-CALL error = %v, want a CALL requirement", err)
	}

	// A connection without a live socket makes the prepared query fail before
	// anything is sent, which must surface as the query error.
	unconnected := &stmt{conn: &conn{mode: ModePG}, query: "CALL p()", name: "x"}
	if _, err := unconnected.execRoutineWithOutputs(context.Background(), nil, []outArgument{output}); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("query error = %v, want driver.ErrBadConn", err)
	}
}

func TestStmtExecRoutineWithOutputsAssignsRow(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgBind); !ok {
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
			{Name: "b", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
		})
		_ = peer.DataRow([][]byte{[]byte("4")})
		_ = peer.CommandComplete("CALL")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	value := int64(0)
	out, err := newOutArgument(sql.Out{Dest: &value})
	if err != nil {
		t.Fatalf("newOutArgument: %v", err)
	}
	prepared := &stmt{conn: physical, query: "CALL p()"}
	if _, err := prepared.execRoutineWithOutputs(context.Background(), nil, []outArgument{out}); err != nil {
		t.Fatalf("execRoutineWithOutputs: %v", err)
	}
	if value != 4 {
		t.Errorf("output = %d, want 4", value)
	}
}
