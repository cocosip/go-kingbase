package kingbase

import (
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
)

// testRewrittenTwoArgs is the profile rewrite of "SELECT ?, ?" shared by the
// placeholder and mode-discovery tests.
const testRewrittenTwoArgs = "SELECT $1, $2"

func TestModeProfiles(t *testing.T) {
	cases := []struct {
		mode    CompatibilityMode
		quotes  string
		bracket bool
		named   bool
		routine bool
	}{
		{ModeAuto, `"`, false, true, false},
		{ModePG, `"`, false, true, false},
		{ModeOracle, `"`, false, false, false},
		{ModeMySQL, "`\"", false, false, false},
		{ModeSQLServer, `"`, true, false, true},
	}
	for _, testCase := range cases {
		profile, hasProfile := testCase.mode.profile()
		if !hasProfile {
			t.Errorf("%s has no profile", testCase.mode)
			continue
		}
		if profile.identifierQuotes != testCase.quotes {
			t.Errorf("%s identifier quotes = %q, want %q", testCase.mode, profile.identifierQuotes, testCase.quotes)
		}
		if profile.bracketQuotes != testCase.bracket {
			t.Errorf("%s bracketQuotes = %t, want %t", testCase.mode, profile.bracketQuotes, testCase.bracket)
		}
		if profile.namedPlaceholders != testCase.named {
			t.Errorf("%s namedPlaceholders = %t, want %t", testCase.mode, profile.namedPlaceholders, testCase.named)
		}
		if profile.routineConvenience != testCase.routine {
			t.Errorf("%s routineConvenience = %t, want %t", testCase.mode, profile.routineConvenience, testCase.routine)
		}
	}
	if _, hasProfile := CompatibilityMode(99).profile(); hasProfile {
		t.Error("unknown mode claims a verified profile")
	}
}

func TestPlanPlaceholdersFollowsProfileQuoting(t *testing.T) {
	backtick := modeProfile{identifierQuotes: "`"}
	query := "SELECT `a?`, ?"
	plan, err := planPlaceholders(backtick, query)
	if err != nil {
		t.Fatalf("backtick plan: %v", err)
	}
	if plan.query != "SELECT `a?`, $1" || plan.args != 1 {
		t.Errorf("backtick plan = %q args %d, want the quoted ? skipped", plan.query, plan.args)
	}
	// The PG profile does not treat backticks as quotes, so both ? are
	// placeholders there: behaviour is profile-driven, not hard-coded.
	pgPlan, err := planPlaceholders(pgModeProfile, query)
	if err != nil {
		t.Fatalf("pg plan: %v", err)
	}
	if pgPlan.args != 2 {
		t.Errorf("pg plan args = %d, want both ? rewritten under the PG profile", pgPlan.args)
	}
	// A bracketed identifier is a quote only when the profile enables it.
	bracket := modeProfile{identifierQuotes: `"`, bracketQuotes: true}
	bracketPlan, err := planPlaceholders(bracket, "SELECT [a?b], ?")
	if err != nil {
		t.Fatalf("bracket plan: %v", err)
	}
	if bracketPlan.query != "SELECT [a?b], $1" || bracketPlan.args != 1 {
		t.Errorf("bracket plan = %q args %d, want the bracketed ? skipped", bracketPlan.query, bracketPlan.args)
	}
}

func TestPlanPlaceholdersKeepsNativeCompatibilityBinds(t *testing.T) {
	// The compatibility modes own :n and @var syntax: those statements pass
	// through with the server-owned parameter count instead of being rewritten.
	for _, mode := range []CompatibilityMode{ModeOracle, ModeMySQL, ModeSQLServer} {
		profile, _ := mode.profile()
		for _, query := range []string{"CALL p(1, :1)", "CALL p(1, :b)", "SELECT @x", "EXEC p @a = 1, @b = @b OUTPUT"} {
			plan, err := planPlaceholders(profile, query)
			if err != nil {
				t.Fatalf("%s %q: %v", mode, query, err)
			}
			if plan.query != query || plan.args != -1 {
				t.Errorf("%s %q -> %q args %d, want native pass-through", mode, query, plan.query, plan.args)
			}
		}
		// Mixing the driver's ? rewrite with a native bind is rejected before
		// sending instead of producing a statement the server cannot parse.
		if _, err := planPlaceholders(profile, "SELECT :1, ?"); err == nil {
			t.Errorf("%s accepted mixed native and ? binds", mode)
		}
	}
	// The PG profile still binds :name/@name as the driver's named arguments
	// (one prefix style per statement).
	pgPlan, err := planPlaceholders(pgModeProfile, "SELECT :a, :b")
	if err != nil {
		t.Fatalf("pg named plan: %v", err)
	}
	if pgPlan.query != testRewrittenTwoArgs || pgPlan.args != 2 || len(pgPlan.names) != 2 {
		t.Errorf("pg named plan = %q args %d names %v", pgPlan.query, pgPlan.args, pgPlan.names)
	}
}

func TestModeSourceStringLabels(t *testing.T) {
	cases := []struct {
		source ModeSource
		want   string
	}{
		{ModeSourceExplicit, "explicit"},
		{ModeSourceStartup, "startup"},
		{ModeSourceQuery, "query"},
		{ModeSourceUnavailable, "unavailable"},
		{ModeSource(99), "explicit"},
	}
	for _, testCase := range cases {
		if got := testCase.source.String(); got != testCase.want {
			t.Errorf("ModeSource(%d).String() = %q, want %q", testCase.source, got, testCase.want)
		}
	}
}

func TestSQLStateDiagnostics(t *testing.T) {
	if got := sqlstate(errors.New("boom")); got != "unsupported" {
		t.Errorf("sqlstate(plain error) = %q, want unsupported", got)
	}
	if got := sqlstate(&Error{}); got != "unsupported" {
		t.Errorf("sqlstate(empty code) = %q, want unsupported", got)
	}
	if got := sqlstate(&Error{Code: "42\x01P"}); got != "SQLSTATE 42?P" {
		t.Errorf("sqlstate(control character) = %q, want a sanitized code", got)
	}
	long := strings.Repeat("A", maxDiagnosticValue+3)
	want := "SQLSTATE " + strings.Repeat("A", maxDiagnosticValue) + "..."
	if got := sqlstate(&Error{Code: long}); got != want {
		t.Errorf("sqlstate(long code) = %q, want %q", got, want)
	}
}

func TestReadSettingsModeBranches(t *testing.T) {
	cases := []struct {
		name      string
		rows      *routineCovRows
		wantMode  CompatibilityMode
		wantFound bool
		wantErr   string
	}{
		{
			name:    "next error",
			rows:    &routineCovRows{errAt: 0, err: errors.New("boom")},
			wantErr: "read pg_settings",
		},
		{
			name:    "name type",
			rows:    &routineCovRows{rows: [][]driver.Value{{int64(1), "pg"}}},
			wantErr: "name has an unexpected type",
		},
		{
			name: "version settings only",
			rows: &routineCovRows{rows: [][]driver.Value{
				{"server_version", "12"},
				{"server_version_num", "120100"},
			}},
		},
		{
			name:    "setting type",
			rows:    &routineCovRows{rows: [][]driver.Value{{"database_mode", int64(1)}}},
			wantErr: "database_mode has an unexpected type",
		},
		{
			name:    "unknown mode",
			rows:    &routineCovRows{rows: [][]driver.Value{{"database_mode", "weird"}}},
			wantErr: "unknown database_mode",
		},
		{
			name: "conflicting reports",
			rows: &routineCovRows{rows: [][]driver.Value{
				{"database_mode", "pg"},
				{"database_mode", "mysql"},
			}},
			wantErr: "conflicting",
		},
		{
			name: "duplicate agrees",
			rows: &routineCovRows{rows: [][]driver.Value{
				{"database_mode", "pg"},
				{"DATABASE_MODE", "pg"},
			}},
			wantMode:  ModePG,
			wantFound: true,
		},
		{
			name:      "trimmed value",
			rows:      &routineCovRows{rows: [][]driver.Value{{"database_mode", " MySQL "}}},
			wantMode:  ModeMySQL,
			wantFound: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			mode, found, err := readSettingsMode(testCase.rows)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("readSettingsMode error = %v, want %q", err, testCase.wantErr)
				}
				return
			}
			if err != nil || found != testCase.wantFound || mode != testCase.wantMode {
				t.Fatalf("readSettingsMode = %s/%t/%v, want %s/%t", mode, found, err, testCase.wantMode, testCase.wantFound)
			}
		})
	}
}

func TestMissingProbeObjectClassification(t *testing.T) {
	if missingProbeObject(errors.New("boom")) {
		t.Error("a plain error was classified as a missing object")
	}
	for _, code := range []string{"42P01", "42703", "42883", "3F000", "42704"} {
		if !missingProbeObject(&Error{Code: code}) {
			t.Errorf("SQLSTATE %s was not classified as a missing object", code)
		}
	}
	if missingProbeObject(&Error{Code: "42501"}) {
		t.Error("a permission error was classified as a missing object")
	}
}
