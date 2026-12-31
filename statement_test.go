package kingbase

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// describePrepared reads Parse/Describe/Sync and answers the prepare exchange.
func describePrepared(peer *testpeer.Conn, wantSQL string, paramOIDs []uint32) bool {
	payload, ok := expectMessage(peer, wire.MsgParse)
	if !ok {
		return false
	}
	name, sql, _, err := wire.DecodeParse(payload)
	if err != nil || sql != wantSQL {
		peer.Errorf("Parse = %q (%q), err %v", name, sql, err)
		return false
	}
	describePayload, ok := expectMessage(peer, wire.MsgDescribe)
	if !ok {
		return false
	}
	kind, described, err := wire.DecodeDescribe(describePayload)
	if err != nil || kind != 'S' || described != name {
		peer.Errorf("Describe = %q/%q, err %v, want statement %q", kind, described, err, name)
		return false
	}
	if _, ok := expectMessage(peer, wire.MsgSync); !ok {
		return false
	}
	if err := peer.WriteMessage(wire.MsgParseComplete, nil); err != nil {
		peer.Errorf("ParseComplete: %v", err)
		return false
	}
	if err := peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription(paramOIDs)); err != nil {
		peer.Errorf("ParameterDescription: %v", err)
		return false
	}
	if err := peer.WriteMessage(wire.MsgNoData, nil); err != nil {
		peer.Errorf("NoData: %v", err)
		return false
	}
	if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
		peer.Errorf("ReadyForQuery: %v", err)
		return false
	}
	return true
}

// readBindRaw asserts the Bind/Describe/Execute/Sync batch with raw parameter
// payloads and explicit per-parameter formats (used by binary parameters).
func readBindRaw(peer *testpeer.Conn, statementName string, wantParams [][]byte, wantFormats []int16, describe bool, wantResultFormats []int16) bool {
	payload, ok := expectMessage(peer, wire.MsgBind)
	if !ok {
		return false
	}
	portal, statement, paramFormats, params, resultFormats, err := wire.DecodeBind(payload)
	if err != nil || statement != statementName {
		peer.Errorf("Bind = %q/%q, err %v, want statement %q", portal, statement, err, statementName)
		return false
	}
	if !slices.Equal(paramFormats, wantFormats) {
		peer.Errorf("Bind parameter formats = %v, want %v", paramFormats, wantFormats)
		return false
	}
	if len(params) != len(wantParams) {
		peer.Errorf("Bind has %d parameters, want %d", len(params), len(wantParams))
		return false
	}
	for i, want := range wantParams {
		if !bytes.Equal(params[i], want) {
			peer.Errorf("Bind parameter %d = %v, want %v", i, params[i], want)
			return false
		}
	}
	if !slices.Equal(resultFormats, wantResultFormats) {
		peer.Errorf("Bind result formats = %v, want %v", resultFormats, wantResultFormats)
		return false
	}
	if describe {
		describePayload, ok := expectMessage(peer, wire.MsgDescribe)
		if !ok {
			return false
		}
		kind, name, err := wire.DecodeDescribe(describePayload)
		if err != nil || kind != 'P' || name != "" {
			peer.Errorf("Describe portal = %q/%q, err %v", kind, name, err)
			return false
		}
	}
	if _, ok := expectMessage(peer, wire.MsgExecute); !ok {
		return false
	}
	_, ok = expectMessage(peer, wire.MsgSync)
	return ok
}

// readBind asserts the Bind/Describe/Execute/Sync batch for a statement.
func readBind(peer *testpeer.Conn, statementName string, wantParams []string, describe bool, wantResultFormats []int16) bool {
	raw := make([][]byte, len(wantParams))
	for i, param := range wantParams {
		raw[i] = []byte(param)
	}
	return readBindRaw(peer, statementName, raw, nil, describe, wantResultFormats)
}

// closeStatement asserts the Close/Sync batch and answers it.
func closeStatement(peer *testpeer.Conn, statementName string) bool {
	payload, ok := expectMessage(peer, wire.MsgClose)
	if !ok {
		return false
	}
	kind, name, err := wire.DecodeClose(payload)
	if err != nil || kind != 'S' || name != statementName {
		peer.Errorf("Close = %q/%q, err %v, want statement %q", kind, name, err, statementName)
		return false
	}
	if _, ok := expectMessage(peer, wire.MsgSync); !ok {
		return false
	}
	if err := peer.WriteMessage(wire.MsgCloseComplete, nil); err != nil {
		peer.Errorf("CloseComplete: %v", err)
		return false
	}
	return peer.ReadyForQuery(wire.StatusIdle) == nil
}

func TestPreparedStatementRoundTrip(t *testing.T) {
	const query = "SELECT id, name FROM t WHERE id = $1"
	var statementName string
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		name, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != query {
			peer.Errorf("Parse = %q, err %v", sql, err)
			return
		}
		statementName = name
		describePayload, ok := expectMessage(peer, wire.MsgDescribe)
		if !ok {
			return
		}
		if kind, described, err := wire.DecodeDescribe(describePayload); err != nil || kind != 'S' || described != name {
			peer.Errorf("Describe = %q/%q, err %v", kind, described, err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		if err := peer.WriteMessage(wire.MsgParseComplete, nil); err != nil {
			peer.Errorf("ParseComplete: %v", err)
			return
		}
		if err := peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{23})); err != nil {
			peer.Errorf("ParameterDescription: %v", err)
			return
		}
		if err := peer.RowDescription(selectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}

		if !readBind(peer, name, []string{"7"}, true, []int16{1}) {
			return
		}
		if err := peer.WriteMessage(wire.MsgBindComplete, nil); err != nil {
			peer.Errorf("BindComplete: %v", err)
			return
		}
		if err := peer.RowDescription(binarySelectColumns()); err != nil {
			peer.Errorf("RowDescription: %v", err)
			return
		}
		if err := peer.DataRow([][]byte{{0, 0, 0, 7}, []byte("alice")}); err != nil {
			peer.Errorf("DataRow: %v", err)
			return
		}
		if err := peer.CommandComplete("SELECT 1"); err != nil {
			peer.Errorf("CommandComplete: %v", err)
			return
		}
		if err := peer.ReadyForQuery(wire.StatusIdle); err != nil {
			peer.Errorf("ReadyForQuery: %v", err)
			return
		}
		if !closeStatement(peer, name) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if statement.NumInput() != 1 {
		t.Errorf("NumInput = %d, want 1", statement.NumInput())
	}
	rows, err := statement.QueryContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: int64(7)}})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	dest := make([]driver.Value, 2)
	if err := rows.Next(dest); err != nil || dest[0] != int64(7) {
		t.Fatalf("row = %v, err %v", dest, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	if statementName == "" {
		t.Error("statement name was empty")
	}
	_ = physical.Close()
}

func TestPreparedStatementExec(t *testing.T) {
	const query = "UPDATE t SET name = $1 WHERE id = $2"
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		name, _, _, err := wire.DecodeParse(payload)
		if err != nil {
			peer.Errorf("DecodeParse: %v", err)
			return
		}
		_, _ = expectMessage(peer, wire.MsgDescribe)
		_, _ = expectMessage(peer, wire.MsgSync)
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{25, 23}))
		_ = peer.WriteMessage(wire.MsgNoData, nil)
		_ = peer.ReadyForQuery(wire.StatusIdle)

		if !readBind(peer, name, []string{testBob, "7"}, false, nil) {
			return
		}
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.CommandComplete("UPDATE 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !closeStatement(peer, name) {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	execResult, err := statement.ExecContext(context.Background(), []driver.NamedValue{
		{Ordinal: 1, Value: testBob},
		{Ordinal: 2, Value: int64(7)},
	})
	if err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
	if affected, err := execResult.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("RowsAffected = %d, %v", affected, err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

func TestPrepareServerErrorKeepsConnection(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		_, _ = expectMessage(peer, wire.MsgParse)
		_, _ = expectMessage(peer, wire.MsgDescribe)
		_, _ = expectMessage(peer, wire.MsgSync)
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "42601"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "syntax error"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	_, err = physical.PrepareContext(context.Background(), "SELECT broken FROM")
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != "42601" {
		t.Fatalf("error = %v, want SQLSTATE 42601", err)
	}
	if physical.netConn == nil {
		t.Error("prepare error retired a reusable connection")
	}
	_ = physical.Close()
}

func TestStatementArgumentMismatchRejectedBeforeSend(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT $1, $2", []uint32{25, 25}) {
			return
		}
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})

	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT $1, $2")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := statement.QueryContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: "a"}}); err == nil ||
		!strings.Contains(err.Error(), "expects 2 arguments") {
		t.Fatalf("error = %v, want parameter-count error", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("statement.Close: %v", err)
	}
	_ = physical.Close()
}

func TestStatementOnRetiredConnection(t *testing.T) {
	statement := &stmt{conn: &conn{}}
	if _, err := statement.QueryContext(context.Background(), nil); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("error = %v, want driver.ErrBadConn", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("Close on retired connection: %v", err)
	}
	if err := statement.Close(); err != nil {
		t.Fatalf("second Close on retired connection: %v", err)
	}
}

// TestPreparedStatementReprepareRejectsRetiredHandle covers an epoch-mismatched
// cached handle whose connection has been retired or whose statement is closed:
// the re-prepare path must report driver.ErrBadConn before sending.
func TestPreparedStatementReprepareRejectsRetiredHandle(t *testing.T) {
	for _, statement := range []*stmt{
		{conn: &conn{}, epoch: 1, closed: true},
		{conn: &conn{}, epoch: 1},
	} {
		if _, err := statement.ExecContext(context.Background(), nil); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("ExecContext with closed=%t error = %v, want driver.ErrBadConn", statement.closed, err)
		}
	}
}

// TestPreparedStatementReprepareHonorsCanceledContext covers a cached handle
// after DEALLOCATE ALL when the caller's context is already canceled: the
// re-Parse must fail before writing.
func TestPreparedStatementReprepareHonorsCanceledContext(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT 1", nil) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if query, err := wire.DecodeQuery(payload); err != nil || query != "DEALLOCATE ALL" {
			peer.Errorf("deallocate query = %q, err %v, want DEALLOCATE ALL", query, err)
			return
		}
		_ = peer.CommandComplete("DEALLOCATE ALL")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := physical.ExecContext(context.Background(), "DEALLOCATE ALL", nil); err != nil {
		t.Fatalf("DEALLOCATE ALL: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := statement.ExecContext(cancelled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecContext with a canceled context = %v, want context.Canceled", err)
	}
	if _, err := statement.QueryContext(cancelled, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryContext with a canceled context = %v, want context.Canceled", err)
	}
	if physical.netConn == nil {
		t.Error("a pre-send cancellation retired the connection")
	}
	_ = physical.Close()
}

// TestPreparedStatementReprepareServerError covers a failed re-Parse (not the
// duplicate-name case): the server error is returned and the connection stays
// available for a later release.
func TestPreparedStatementReprepareServerError(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT 1", nil) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if query, err := wire.DecodeQuery(payload); err != nil || query != "DEALLOCATE ALL" {
			peer.Errorf("deallocate query = %q, err %v, want DEALLOCATE ALL", query, err)
			return
		}
		_ = peer.CommandComplete("DEALLOCATE ALL")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if _, ok := expectMessage(peer, wire.MsgParse); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "42601"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "syntax error"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := physical.ExecContext(context.Background(), "DEALLOCATE ALL", nil); err != nil {
		t.Fatalf("DEALLOCATE ALL: %v", err)
	}
	_, err = statement.ExecContext(context.Background(), nil)
	var serverErr *Error
	if !errors.As(err, &serverErr) || serverErr.Code != "42601" {
		t.Fatalf("re-prepare error = %v, want SQLSTATE 42601", err)
	}
	if physical.netConn == nil {
		t.Error("a definite re-prepare server error retired the connection")
	}
	_ = physical.Close()
}

type countingValuer struct {
	calls int
}

func (v *countingValuer) Value() (driver.Value, error) {
	v.calls++
	return "resolved", nil
}

func TestCheckNamedValue(t *testing.T) {
	physical := &conn{}
	valuer := &countingValuer{}
	cases := []struct {
		name      string
		argument  driver.NamedValue
		want      driver.Value
		wantErr   string
		wantCalls int
	}{
		{
			name:     "named parameter retained",
			argument: driver.NamedValue{Ordinal: 1, Name: "id", Value: int64(1)},
			want:     int64(1),
		},
		{
			name:     "uint64 above int64 preserved",
			argument: driver.NamedValue{Ordinal: 1, Value: uint64(1 << 63)},
			want:     uint64(1 << 63),
		},
		{
			name:     "uint64 full range preserved",
			argument: driver.NamedValue{Ordinal: 1, Value: ^uint64(0)},
			want:     ^uint64(0),
		},
		{
			name:     "varchar wrapper preserved",
			argument: driver.NamedValue{Ordinal: 1, Value: VarChar("alice")},
			want:     VarChar("alice"),
		},
		{
			name:     "datetime wrapper preserved",
			argument: driver.NamedValue{Ordinal: 1, Value: DateTime1(time.Unix(1, 0).UTC())},
			want:     DateTime1(time.Unix(1, 0).UTC()),
		},
		{
			name:      "valuer resolved once",
			argument:  driver.NamedValue{Ordinal: 2, Value: valuer},
			want:      "resolved",
			wantCalls: 1,
		},
		{
			name:     "nil stays nil",
			argument: driver.NamedValue{Ordinal: 3, Value: nil},
			want:     nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			valuer.calls = 0
			argument := tc.argument
			err := physical.CheckNamedValue(&argument)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckNamedValue: %v", err)
			}
			if argument.Value != tc.want {
				t.Errorf("value = %#v, want %#v", argument.Value, tc.want)
			}
			if valuer.calls != tc.wantCalls {
				t.Errorf("Valuer calls = %d, want %d", valuer.calls, tc.wantCalls)
			}
		})
	}
}

// TestNumInputPerMode pins the logical NumInput contract: the server count is
// authoritative everywhere except SQLServer mode, where the statement profile
// reports -1 and bindValues keeps validating the binding plan.
func TestNumInputPerMode(t *testing.T) {
	paramOIDs := []uint32{23}
	for _, mode := range []CompatibilityMode{ModePG, ModeOracle, ModeMySQL} {
		prepared := &stmt{conn: &conn{mode: mode}, paramOIDs: paramOIDs}
		if got := prepared.NumInput(); got != 1 {
			t.Errorf("%s NumInput = %d, want 1", mode, got)
		}
	}
	prepared := &stmt{conn: &conn{mode: ModeSQLServer}, paramOIDs: paramOIDs}
	if got := prepared.NumInput(); got != -1 {
		t.Errorf("SQLServer NumInput = %d, want -1", got)
	}
	values := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}, {Ordinal: 2, Value: int64(2)}}
	for _, mode := range []CompatibilityMode{ModePG, ModeSQLServer} {
		prepared := &stmt{
			conn:      &conn{mode: mode},
			paramOIDs: paramOIDs,
			plan:      placeholderPlan{args: 1},
		}
		if _, err := prepared.bindValues(values); err == nil ||
			!strings.Contains(err.Error(), "statement expects 1 arguments, got 2") {
			t.Errorf("%s mismatch error = %v, want the binding-plan error", mode, err)
		}
	}
}

// TestPreparedStatementRepreparesAfterDeallocateAll proves a cached handle from
// before DEALLOCATE ALL/DISCARD ALL is re-parsed on the same connection instead
// of binding a server statement that no longer exists.
func TestPreparedStatementRepreparesAfterDeallocateAll(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT 1", nil) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if query, err := wire.DecodeQuery(payload); err != nil || query != "DEALLOCATE ALL" {
			peer.Errorf("deallocate query = %q, err %v, want DEALLOCATE ALL", query, err)
			return
		}
		_ = peer.CommandComplete("DEALLOCATE ALL")
		_ = peer.ReadyForQuery(wire.StatusIdle)

		if !describePrepared(peer, "SELECT 1", nil) {
			return
		}
		if !readBind(peer, "kb_stmt_0", nil, false, nil) {
			return
		}
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if !closeStatement(peer, "kb_stmt_0") {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := physical.ExecContext(context.Background(), "DEALLOCATE ALL", nil); err != nil {
		t.Fatalf("DEALLOCATE ALL: %v", err)
	}
	if _, err := statement.ExecContext(context.Background(), nil); err != nil {
		t.Errorf("statement Exec after DEALLOCATE ALL = %v, want a transparent re-prepare", err)
	}
	if physical.netConn == nil {
		t.Error("a transparent re-prepare retired the synchronized connection")
	}
	if err := statement.Close(); err != nil {
		t.Errorf("Close after re-prepare = %v", err)
	}
	_ = physical.Close()
}

// TestPreparedStatementReprepareKeepsExistingStatement covers a reset statement
// that failed before deallocating: the re-Parse sees duplicate_prepared_statement
// and the cached handle stays valid.
func TestPreparedStatementReprepareKeepsExistingStatement(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT 1", nil) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgQuery)
		if !ok {
			return
		}
		if query, err := wire.DecodeQuery(payload); err != nil || query != "DEALLOCATE ALL" {
			peer.Errorf("deallocate query = %q, err %v, want DEALLOCATE ALL", query, err)
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "42501"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "permission denied"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)

		parsePayload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		name, sql, _, err := wire.DecodeParse(parsePayload)
		if err != nil || sql != "SELECT 1" {
			peer.Errorf("re-Parse = %q, err %v", sql, err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.ErrorResponse(
			wire.ErrorField{Code: wire.ErrorSeverity, Value: testSeverity},
			wire.ErrorField{Code: wire.ErrorCode, Value: "42P05"},
			wire.ErrorField{Code: wire.ErrorMessage, Value: "prepared statement already exists"},
		)
		_ = peer.ReadyForQuery(wire.StatusIdle)

		if !readBind(peer, name, nil, false, nil) {
			return
		}
		_ = peer.WriteMessage(wire.MsgBindComplete, nil)
		_ = peer.CommandComplete("SELECT 1")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	statement := prepared.(*stmt)
	if _, err := physical.ExecContext(context.Background(), "DEALLOCATE ALL", nil); err == nil {
		t.Fatal("failed DEALLOCATE ALL returned nil")
	}
	if _, err := statement.ExecContext(context.Background(), nil); err != nil {
		t.Errorf("statement Exec after the failed reset = %v, want the existing statement to stay usable", err)
	}
	if physical.netConn == nil {
		t.Error("duplicate prepared statement error retired the connection")
	}
	_ = physical.Close()
}
