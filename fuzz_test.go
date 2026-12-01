package kingbase

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// FuzzPlanPlaceholders checks the placeholder planner's invariants on arbitrary
// input: it never panics, a native pass-through is byte-identical to the input,
// a named plan counts exactly its names, and a statement built from the plain
// alphabet rewrites every ? to the next $n in order.
func FuzzPlanPlaceholders(f *testing.F) {
	for _, seed := range []string{
		"SELECT $1, ?", "SELECT ?", "SELECT '?', ?", `SELECT "?", ?`,
		"SELECT $1::pg_catalog.int4", "SELECT :name", "SELECT @name",
		"CALL p(1, :1)", "SELECT $$?$$, ?", "SELECT /* ? */ ?",
		"SELECT [a?b], ?", "SELECT `a?`, ?", "SELECT E'\\'', ?",
		"SELECT $tag$?$tag$, ?", "SELECT ?||?", "SELECT 2",
	} {
		f.Add(seed)
	}
	profiles := []modeProfile{pgModeProfile, oracleModeProfile, mysqlModeProfile, sqlserverModeProfile}
	f.Fuzz(func(t *testing.T, query string) {
		for _, profile := range profiles {
			plan, err := planPlaceholders(profile, query)
			if err != nil {
				continue
			}
			if plan.args < -1 {
				t.Fatalf("plan for %q has args %d", query, plan.args)
			}
			if plan.args == -1 && plan.query != query {
				t.Fatalf("native pass-through rewrote %q to %q", query, plan.query)
			}
			if len(plan.names) != 0 && plan.args != len(plan.names) {
				t.Fatalf("plan for %q has args %d and %d names", query, plan.args, len(plan.names))
			}
		}
		if !plainQuestionSQL(query) {
			return
		}
		plan, err := planPlaceholders(pgModeProfile, query)
		if err != nil {
			t.Fatalf("plain query %q rejected: %v", query, err)
		}
		var want strings.Builder
		count := 0
		for i := 0; i < len(query); i++ {
			if query[i] != '?' {
				want.WriteByte(query[i])
				continue
			}
			count++
			want.WriteByte('$')
			want.WriteString(strconv.Itoa(count))
		}
		if plan.query != want.String() || plan.args != count || plan.names != nil {
			t.Fatalf("plan for %q = %q args %d names %v, want %q args %d",
				query, plan.query, plan.args, plan.names, want.String(), count)
		}
	})
}

// plainQuestionSQL reports whether query is built only from identifier
// characters, spaces and ? so the rewrite is unambiguous.
func plainQuestionSQL(query string) bool {
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case c == '?' || c == ' ' || c == '_':
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// FuzzArrayText checks that a successfully parsed text array can be encoded back
// and re-parsed to the same elements, and that scanning never panics.
func FuzzArrayText(f *testing.F) {
	for _, seed := range []string{
		"{}", "{1}", "{1,2,3}", "{NULL}", `{"a","b"}`, `{{"a","b"},{"c","d"}}`,
		"{1,2,3}extra", `{"a\"b"}`, "[1:2]={5,6}", "{ }", "{{}}", `{"\\"}`, "{1,2", "}",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		var first Array[string]
		if err := first.Scan(text); err != nil {
			return
		}
		value, err := first.Value()
		if err != nil {
			t.Fatalf("a parsed array %q cannot be encoded: %v", text, err)
		}
		encoded, ok := value.(string)
		if !ok {
			t.Fatalf("Array[string].Value = %T, want string", value)
		}
		var second Array[string]
		if err := second.Scan(encoded); err != nil {
			t.Fatalf("encoded array %q does not round-trip: %v", encoded, err)
		}
		if !second.Valid || !slices.Equal(first.Elements, second.Elements) ||
			!slices.Equal(first.Dimensions, second.Dimensions) {
			t.Fatalf("round trip changed %q into %q: %+v -> %+v", text, encoded, first, second)
		}
	})
}
