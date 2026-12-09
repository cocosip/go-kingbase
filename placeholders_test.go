package kingbase

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func TestPlanPlaceholders(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
		args  int
	}{
		{"question marks", "SELECT ?, ? FROM t WHERE a = ?", "SELECT $1, $2 FROM t WHERE a = $3", 3},
		{"explicit", "SELECT $2, $1", "SELECT $2, $1", 2},
		{"none", "SELECT 1", "SELECT 1", 0},
		{"cast", "SELECT a::text FROM t", "SELECT a::text FROM t", 0},
		{"operators", "SELECT data ?| array['a'], data ?& array['b'], data::jsonb @> '{}'", "SELECT data ?| array['a'], data ?& array['b'], data::jsonb @> '{}'", 0},
		{"jsonpath operator", "SELECT data @? '$.a' FROM t", "SELECT data @? '$.a' FROM t", 0},
		{"array slices", "SELECT arr[1:n], payload[:length(payload)] FROM t", "SELECT arr[1:n], payload[:length(payload)] FROM t", 0},
		// A '?' that starts a longer operator run is an operand, not an
		// operator byte: the concatenation must keep its left placeholder.
		{"concatenated placeholders", "SELECT ?||?", "SELECT $1||$2", 2},
		{"concatenated like operand", "SELECT name FROM t WHERE name LIKE ?||'%'", "SELECT name FROM t WHERE name LIKE $1||'%'", 1},
		{"concatenation in predicate", "SELECT ?||?||?", "SELECT $1||$2||$3", 3},
		// The two-byte jsonb operators still pass through.
		{"jsonb containment beside a placeholder", "SELECT data ?| array[?]", "SELECT data ?| array[$1]", 1},
		// The text-search match operator is not two named placeholders.
		{"text search operator", "SELECT to_tsvector(body) @@ plainto_tsquery('x') FROM t", "SELECT to_tsvector(body) @@ plainto_tsquery('x') FROM t", 0},
		{"text search operator with placeholder", "SELECT to_tsvector(body) @@ plainto_tsquery(?) FROM t", "SELECT to_tsvector(body) @@ plainto_tsquery($1) FROM t", 1},
		{"dollar in identifier", "SELECT foo$1, bar FROM t", "SELECT foo$1, bar FROM t", 0},
		{"dollar in identifier with placeholder", "SELECT foo$1, ? FROM t", "SELECT foo$1, $1 FROM t", 1},
		{"named colon", "SELECT * FROM t WHERE id = :id AND name = :name", "SELECT * FROM t WHERE id = $1 AND name = $2", 2},
		{"named repeated", "SELECT :id, :id + 1", "SELECT $1, $1 + 1", 1},
		{"named at", "SELECT * FROM t WHERE id = @id", "SELECT * FROM t WHERE id = $1", 1},
		{"unterminated quote", "SELECT 'a?b", "SELECT 'a?b", 0},
		{"doubled quotes", "SELECT '', '' , ?", "SELECT '', '' , $1", 1},
		{
			"literals and comments",
			"SELECT 'a?b', \"c?\", E'e\\'?', $$?$$, $tag$?$tag$ -- ?\n/* ? /* ? */ */, ?",
			"SELECT 'a?b', \"c?\", E'e\\'?', $$?$$, $tag$?$tag$ -- ?\n/* ? /* ? */ */, $1",
			1,
		},
		{
			"line comment ends at carriage return",
			"SELECT 1 -- note\rSELECT ?",
			"SELECT 1 -- note\rSELECT $1",
			1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := planPlaceholders(pgModeProfile, tc.query)
			if err != nil {
				t.Fatalf("planPlaceholders: %v", err)
			}
			if plan.query != tc.want {
				t.Errorf("query = %q, want %q", plan.query, tc.want)
			}
			if plan.args != tc.args {
				t.Errorf("args = %d, want %d", plan.args, tc.args)
			}
		})
	}
}

func TestPlanPlaceholdersTargets(t *testing.T) {
	plan, err := planPlaceholders(pgModeProfile,
		`SELECT $1::pg_catalog.int4, $2::int4, $3 :: PG_CATALOG.BYTEA, $4::pg_catalog.int4[]`)
	if err != nil {
		t.Fatalf("planPlaceholders: %v", err)
	}
	if len(plan.targets) != 2 {
		t.Fatalf("targets = %v, want indexes 1 and 3", plan.targets)
	}
	if got := plan.targets[1]; got != (targetRef{schema: "pg_catalog", name: pgTypeInt4}) {
		t.Errorf("target 1 = %v", got)
	}
	if got := plan.targets[3]; got != (targetRef{schema: "pg_catalog", name: pgTypeBytea}) {
		t.Errorf("target 3 = %v", got)
	}
	if _, ok := plan.targets[2]; ok {
		t.Error("unqualified cast selected a target")
	}
	if _, ok := plan.targets[4]; ok {
		t.Error("array cast selected a scalar target")
	}

	conflict, err := planPlaceholders(pgModeProfile,
		`SELECT $1::pg_catalog.int4, $1::pg_catalog.int8`)
	if err != nil {
		t.Fatalf("planPlaceholders: %v", err)
	}
	if len(conflict.targets) != 0 {
		t.Errorf("conflicting casts kept target %v", conflict.targets)
	}

	question, err := planPlaceholders(pgModeProfile, `SELECT ?::pg_catalog.int4`)
	if err != nil {
		t.Fatalf("planPlaceholders: %v", err)
	}
	if question.query != "SELECT $1::pg_catalog.int4" ||
		question.targets[1] != (targetRef{schema: "pg_catalog", name: pgTypeInt4}) {
		t.Errorf("question plan = %q targets %v", question.query, question.targets)
	}
}

func TestPlanPlaceholdersRejects(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
	}{
		{"mixed", "SELECT ? WHERE a = $1", "mixed"},
		{"mixed reverse", "SELECT $1 WHERE a = ?", "mixed"},
		{"mixed named question", "SELECT :id WHERE a = ?", "mixed"},
		{"mixed named explicit", "SELECT @id WHERE a = $1", "mixed"},
		{"mixed named prefixes", "SELECT :id, @other", "mixed @ and :"},
		{"zero index", "SELECT $0", "invalid placeholder"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := planPlaceholders(pgModeProfile, tc.query); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("planPlaceholders(%q) = %v, want %q", tc.query, err, tc.want)
			}
		})
	}
}

func TestQueryRewritesQuestionPlaceholders(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != testRewrittenTwoArgs {
			peer.Errorf("parse sql = %q err %v", sql, err)
			return
		}
		payload, ok = expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(payload)
		if err != nil || len(params) != 2 || string(params[0]) != "42" || string(params[1]) != testHello {
			peer.Errorf("bind params = %q err %v", params, err)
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
		_ = peer.SendResult([]wire.ColumnDescription{
			{Name: "n", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 1},
		}, [][][]byte{{[]byte("1")}}, "SELECT 1", wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	rows, err := physical.QueryContext(context.Background(), "SELECT ?, ?", []driver.NamedValue{
		{Ordinal: 1, Value: int64(42)},
		{Ordinal: 2, Value: testHello},
	})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	_ = rows.Close()
}

func TestQueryArgumentCountMismatchFailsBeforeSend(t *testing.T) {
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
	_, err = physical.QueryContext(context.Background(), "SELECT ?", []driver.NamedValue{
		{Ordinal: 1, Value: int64(1)},
		{Ordinal: 2, Value: int64(2)},
	})
	if err == nil || !strings.Contains(err.Error(), "expects 1 arguments, got 2") {
		t.Fatalf("QueryContext = %v, want an argument-count error", err)
	}
	if physical.netConn == nil {
		t.Error("connection was retired for a pre-send count error")
	}
}

func TestPrepareRewritesQuestionPlaceholders(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != "SELECT $1" {
			peer.Errorf("parse sql = %q err %v", sql, err)
			return
		}
		if _, ok := expectMessage(peer, wire.MsgDescribe); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgParseComplete, nil)
		_ = peer.WriteMessage(wire.MsgParameterDescription, wire.EncodeParameterDescription([]uint32{23}))
		_ = peer.RowDescription([]wire.ColumnDescription{
			{Name: "n", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 1},
		})
		_ = peer.ReadyForQuery(wire.StatusIdle)
		if _, ok := expectMessage(peer, wire.MsgClose); !ok {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgSync); !ok {
			return
		}
		_ = peer.WriteMessage(wire.MsgCloseComplete, nil)
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	prepared, err := physical.PrepareContext(context.Background(), "SELECT ?")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	if prepared.NumInput() != 1 {
		t.Errorf("NumInput = %d, want 1", prepared.NumInput())
	}
	if err := prepared.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	_ = physical.Close()
}

func TestNonPGModeRewritesQuestionPlaceholders(t *testing.T) {
	for _, mode := range []CompatibilityMode{ModeOracle, ModeMySQL, ModeSQLServer} {
		t.Run(mode.String(), func(t *testing.T) {
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				if !startupOK(peer) {
					return
				}
				payload, ok := expectMessage(peer, wire.MsgParse)
				if !ok {
					return
				}
				_, sql, _, err := wire.DecodeParse(payload)
				if err != nil || sql != testRewrittenTwoArgs {
					peer.Errorf("parse sql = %q err %v, want ? rewritten to $n", sql, err)
					return
				}
				payload, ok = expectMessage(peer, wire.MsgBind)
				if !ok {
					return
				}
				if _, _, _, params, _, err := wire.DecodeBind(payload); err != nil || len(params) != 2 {
					peer.Errorf("bind params = %q err %v", params, err)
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
				_ = peer.SendResult([]wire.ColumnDescription{
					{Name: "n", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 1},
				}, [][][]byte{{[]byte("1")}}, "SELECT 1", wire.StatusIdle)
				waitTerminate(peer)
			})
			cfg := peerConfig(t, srv, "")
			cfg.CompatibilityMode = mode
			physical, err := (&Connector{cfg: cfg}).Connect(context.Background())
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			connection := physical.(*conn)
			defer func() { _ = connection.Close() }()
			rows, err := connection.QueryContext(context.Background(), "SELECT ?, ?", []driver.NamedValue{
				{Ordinal: 1, Value: int64(7)},
				{Ordinal: 2, Value: int64(8)},
			})
			if err != nil {
				t.Fatalf("QueryContext: %v", err)
			}
			_ = rows.Close()
		})
	}
}

func TestExecRewritesQuestionPlaceholders(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != "SELECT $1" {
			peer.Errorf("parse sql = %q err %v", sql, err)
			return
		}
		payload, ok = expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(payload)
		if err != nil || len(params) != 1 || string(params[0]) != "7" {
			peer.Errorf("bind params = %q err %v", params, err)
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
		_ = peer.CommandComplete("SELECT 0")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	if _, err := physical.ExecContext(context.Background(), "SELECT ?", []driver.NamedValue{
		{Ordinal: 1, Value: int64(7)},
	}); err != nil {
		t.Fatalf("ExecContext: %v", err)
	}
}

func TestExecZeroArgumentCountMismatchFailsBeforeSend(t *testing.T) {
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
	_, err = physical.ExecContext(context.Background(), "DELETE FROM t WHERE id = ?", nil)
	if err == nil || !strings.Contains(err.Error(), "expects 1 arguments, got 0") {
		t.Fatalf("ExecContext = %v, want a pre-send argument-count error", err)
	}
	if physical.netConn == nil {
		t.Error("connection was retired for a pre-send count error")
	}
}

func TestQueryBindsNamedPlaceholders(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		payload, ok := expectMessage(peer, wire.MsgParse)
		if !ok {
			return
		}
		_, sql, _, err := wire.DecodeParse(payload)
		if err != nil || sql != "SELECT $1, $1, $2" {
			peer.Errorf("parse sql = %q err %v", sql, err)
			return
		}
		payload, ok = expectMessage(peer, wire.MsgBind)
		if !ok {
			return
		}
		_, _, _, params, _, err := wire.DecodeBind(payload)
		if err != nil || len(params) != 2 || string(params[0]) != "7" || string(params[1]) != testColumnName {
			peer.Errorf("bind params = %q err %v", params, err)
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
		_ = peer.SendResult([]wire.ColumnDescription{
			{Name: "n", TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0},
		}, [][][]byte{{[]byte("1")}}, "SELECT 1", wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	rows, err := physical.QueryContext(context.Background(), "SELECT :id, :id, :name", []driver.NamedValue{
		{Name: "id", Value: int64(7)},
		{Name: "name", Value: "name"},
	})
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestNamedBindingRejectsMissingUnknownAndDuplicate(t *testing.T) {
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
	cases := []struct {
		name string
		args []driver.NamedValue
		want string
	}{
		{"missing", []driver.NamedValue{{Name: "id", Value: int64(1)}}, "missing named parameter"},
		{"unknown", []driver.NamedValue{{Name: "id", Value: int64(1)}, {Name: "other", Value: int64(2)}}, "unknown named parameter"},
		{"duplicate", []driver.NamedValue{{Name: "id", Value: int64(1)}, {Name: "id", Value: int64(2)}}, "duplicate named parameter"},
		{"positional", []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}, "require sql.Named"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := physical.QueryContext(context.Background(), "SELECT :id, :name", testCase.args)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want %q", err, testCase.want)
			}
		})
	}
	if physical.netConn == nil {
		t.Error("connection was retired for a pre-send binding error")
	}
}

func TestPrepareRewritesNamedPlaceholders(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if !describePrepared(peer, "SELECT * FROM t WHERE id = $1", []uint32{23}) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()
	statement, err := physical.PrepareContext(context.Background(), "SELECT * FROM t WHERE id = :id")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	if statement == nil {
		t.Fatal("PrepareContext returned a nil statement")
	}
}
