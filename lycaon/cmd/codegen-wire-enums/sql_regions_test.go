package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/wireschema"
)

func groupedFixture() EnumDef {
	return EnumDef{
		Name:   "MergeState",
		Groups: map[string]string{"in_flight": "still merging", "done": "ended"},
		Values: []EnumValue{
			{ID: "pending", Groups: []string{"in_flight"}},
			{ID: "merged", Groups: []string{"done"}},
			{ID: "it's", Groups: []string{"in_flight"}},
		},
	}
}

func TestSQLRegionsListTheirGroupInVocabOrder(t *testing.T) {
	e := groupedFixture()
	enums := map[string]EnumDef{e.Name: e}
	source := "SELECT 1 WHERE a IN (\n  -- codegen:MergeState.in_flight:start\n  'stale'\n  -- codegen:MergeState.in_flight:end\n) AND b NOT IN (\n\t-- codegen:MergeState:start\n\t-- codegen:MergeState:end\n);\n"
	out, regions, err := renderSQLRegions(enums, nil, []byte(source))
	testutil.FailErr(t, "render regions", err)
	if regions != 2 {
		t.Fatalf("regions = %d, want 2", regions)
	}
	for _, group := range append(e.groupNames(), "") {
		values, err := e.groupValues(group)
		testutil.FailErr(t, "group values", err)
		literals := make([]string, len(values))
		for i, value := range values {
			literals[i] = "'" + strings.ReplaceAll(value.ID, "'", "''") + "'"
		}
		line := strings.Join(literals, ", ")
		if group != "done" && !strings.Contains(string(out), line+"\n") {
			t.Fatalf("group %q list %s missing from:\n%s", group, line, out)
		}
	}
	again, _, err := renderSQLRegions(enums, nil, out)
	testutil.FailErr(t, "render rendered regions", err)
	if string(again) != string(out) {
		t.Fatalf("rendering is not stable:\n%s\n---\n%s", out, again)
	}
	plain, regions, err := renderSQLRegions(enums, nil, []byte("SELECT 1;\n"))
	testutil.FailErr(t, "render plain SQL", err)
	if regions != 0 || string(plain) != "SELECT 1;\n" {
		t.Fatalf("SQL without regions changed: %q (%d regions)", plain, regions)
	}
}

func TestSQLRegionsRefuseMalformedMarkers(t *testing.T) {
	e := groupedFixture()
	enums := map[string]EnumDef{e.Name: e}
	for _, source := range []string{
		"-- codegen:Unknown:start\n-- codegen:Unknown:end\n",
		"-- codegen:MergeState.unknown:start\n-- codegen:MergeState.unknown:end\n",
		"-- codegen:MergeState:start\n",
		"-- codegen:MergeState:start\n-- codegen:MergeState.done:end\n",
		"-- codegen:MergeState:end\n",
		"-- codegen:MergeState:start\n-- codegen:MergeState.done:start\n-- codegen:MergeState.done:end\n-- codegen:MergeState:end\n",
	} {
		if _, _, err := renderSQLRegions(enums, nil, []byte(source)); err == nil {
			t.Fatalf("malformed regions rendered:\n%s", source)
		}
	}
}

func TestGroupsAreDeclaredAndPopulated(t *testing.T) {
	valid := groupedFixture()
	testutil.FailErr(t, "valid groups", valid.validateGroups())
	for _, e := range []EnumDef{
		{Name: "A", Groups: map[string]string{"In-Flight": "x"}, Values: []EnumValue{{ID: "a", Groups: []string{"In-Flight"}}}},
		{Name: "A", Groups: map[string]string{"open": " "}, Values: []EnumValue{{ID: "a", Groups: []string{"open"}}}},
		{Name: "A", Groups: map[string]string{"open": "x"}, Values: []EnumValue{{ID: "a", Groups: []string{"closed"}}}},
		{Name: "A", Groups: map[string]string{"open": "x"}, Values: []EnumValue{{ID: "a", Groups: []string{"open", "open"}}}},
		{Name: "A", Groups: map[string]string{"open": "x"}, Values: []EnumValue{{ID: "a"}}},
	} {
		if err := e.validateGroups(); err == nil {
			t.Fatalf("invalid groups accepted: %+v", e)
		}
	}
	if _, err := valid.groupValues("closed"); err == nil {
		t.Fatal("an undeclared group listed values")
	}
}

func TestRenderGoEmitsGroupMembership(t *testing.T) {
	e := groupedFixture()
	e.Values[2].ID = "rebasing"
	e.GoConstPrefix = new(e.Name)
	body, err := renderGo(e)
	testutil.FailErr(t, "renderGo", err)
	s := string(body)
	for _, group := range e.groupNames() {
		exported := wireschema.SnakeToExported(group)
		values, err := e.groupValues(group)
		testutil.FailErr(t, "group values", err)
		names := make([]string, len(values))
		for i, value := range values {
			names[i], err = e.constName(value)
			testutil.FailErr(t, "const name", err)
		}
		for _, want := range []string{
			"func (v MergeState) Is" + exported + "() bool",
			"case " + strings.Join(names, ", ") + ":",
			"func MergeState" + exported + "Values() []MergeState",
			"return []MergeState{" + strings.Join(names, ", ") + "}",
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("missing %q in:\n%s", want, s)
			}
		}
	}
}

func rankedFixture() EnumDef {
	return EnumDef{
		Name:   "LedgerState",
		Ranks:  map[string]string{"sort": "display order"},
		Groups: map[string]string{"live": "still reported"},
		Values: []EnumValue{
			{ID: "open", Groups: []string{"live"}, Rank: map[string]int{"sort": 1}},
			{ID: "fixed", Rank: map[string]int{"sort": 0}},
			{ID: "legacy", Retired: true, Rank: map[string]int{"sort": 2}},
		},
	}
}

// A rank region holds one arm per value, retired ones included, and a full
// list and the wire admit retired values, which stored rows may hold.
func TestSQLRegionsRenderRanksAndRetiredValues(t *testing.T) {
	e := rankedFixture()
	testutil.FailErr(t, "valid ranks", e.validateRanks())
	testutil.FailErr(t, "valid groups", e.validateGroups())
	enums := map[string]EnumDef{e.Name: e}
	source := "CASE s\n-- codegen:LedgerState#sort:start\n-- codegen:LedgerState#sort:end\nEND IN (\n-- codegen:LedgerState:start\n-- codegen:LedgerState:end\n)\n"
	out, regions, err := renderSQLRegions(enums, nil, []byte(source))
	testutil.FailErr(t, "render regions", err)
	if regions != 2 {
		t.Fatalf("regions = %d, want 2", regions)
	}
	for _, value := range e.Values {
		arm := fmt.Sprintf("WHEN %s THEN %d", sqlLiteral(value.ID), value.Rank["sort"])
		if !strings.Contains(string(out), arm) || strings.Count(string(out), sqlLiteral(value.ID)) != 2 {
			t.Fatalf("value %q missing from rendered regions:\n%s", value.ID, out)
		}
	}
	wire := string(renderOpenAPI(e))
	for _, value := range e.Values {
		if !strings.Contains(wire, "        - "+value.ID+"\n") {
			t.Fatalf("wire enum lacks %q:\n%s", value.ID, wire)
		}
	}
	if _, _, err := renderSQLRegions(enums, nil, []byte("-- codegen:LedgerState#unknown:start\n-- codegen:LedgerState#unknown:end\n")); err == nil {
		t.Fatal("undeclared rank rendered")
	}
}

func TestRanksRefuseMissingDuplicateAndUndeclaredPositions(t *testing.T) {
	for name, mutate := range map[string]func(*EnumDef){
		"missing position":   func(e *EnumDef) { e.Values[0].Rank = nil },
		"duplicate position": func(e *EnumDef) { e.Values[1].Rank = map[string]int{"sort": 1} },
		"undeclared rank":    func(e *EnumDef) { e.Values[0].Rank["other"] = 9 },
		"no description":     func(e *EnumDef) { e.Ranks["sort"] = " " },
		"retired in group":   func(e *EnumDef) { e.Values[2].Groups = []string{"live"} },
	} {
		t.Run(name, func(t *testing.T) {
			e := rankedFixture()
			mutate(&e)
			if e.validateRanks() == nil && e.validateGroups() == nil {
				t.Fatal("invalid vocabulary accepted")
			}
		})
	}
}

// A predicate renders the same clauses into SQL over any alias and into Go,
// and refuses values its vocabulary does not declare.
func TestPredicatesRenderEveryClauseInSQLAndGo(t *testing.T) {
	e := groupedFixture()
	e.GoConstPrefix = new(e.Name)
	p := PredicateDef{Name: "OpenMerge", Description: "A merge still open.", GoType: "Row", All: []PredicateClause{
		{Column: "state", Field: "State", Vocabulary: e.Name, NotIn: []string{"merged"}},
		{Column: "held", Field: "Held", Unset: true},
	}}
	testutil.FailErr(t, "valid predicate", p.validate("OpenMerge.yaml", map[string]EnumDef{e.Name: e}))
	out, regions, err := renderSQLRegions(map[string]EnumDef{e.Name: e}, map[string]PredicateDef{p.Name: p},
		[]byte("WHERE\n  -- codegen:OpenMerge@NEW:start\n  -- codegen:OpenMerge@NEW:end\n"))
	testutil.FailErr(t, "render predicate region", err)
	want := "NEW.state NOT IN ('merged') AND NEW.held = 0"
	if regions != 1 || !strings.Contains(string(out), want) {
		t.Fatalf("predicate region = %q, want %q", out, want)
	}
	goSource, err := renderGoPredicates([]PredicateDef{p}, []EnumDef{e})
	testutil.FailErr(t, "render Go predicate", err)
	for _, term := range []string{"row.State != MergeStateMerged", "!row.Held"} {
		if !strings.Contains(string(goSource), term) {
			t.Fatalf("Go predicate lacks %q:\n%s", term, goSource)
		}
	}
	bad := p
	bad.All = []PredicateClause{{Column: "state", Field: "State", Vocabulary: e.Name, In: []string{"unknown"}}}
	if bad.validate("OpenMerge.yaml", map[string]EnumDef{e.Name: e}) == nil {
		t.Fatal("predicate naming an undeclared value accepted")
	}
}

// A value region renders each current value alone and refuses a retired or
// undeclared one.
func TestSQLValueRegionsRenderOnlyCurrentValues(t *testing.T) {
	e := rankedFixture()
	enums := map[string]EnumDef{e.Name: e}
	for _, value := range e.Values {
		source := "x = \n-- codegen:LedgerState=" + value.ID + ":start\n-- codegen:LedgerState=" + value.ID + ":end\n"
		out, _, err := renderSQLRegions(enums, nil, []byte(source))
		if value.Retired {
			if err == nil {
				t.Fatalf("retired value %q rendered", value.ID)
			}
			continue
		}
		testutil.FailErr(t, "render value "+value.ID, err)
		if strings.Count(string(out), sqlLiteral(value.ID)) != 1 {
			t.Fatalf("value %q not rendered once:\n%s", value.ID, out)
		}
	}
	if _, _, err := renderSQLRegions(enums, nil, []byte("-- codegen:LedgerState=unknown:start\n-- codegen:LedgerState=unknown:end\n")); err == nil {
		t.Fatal("undeclared value rendered")
	}
}

// An untyped vocabulary renders its constants as plain strings and nothing
// that needs a named type.
func TestUntypedVocabularyRendersPlainConstants(t *testing.T) {
	e := rankedFixture()
	e.GoUntyped, e.GoPackage, e.goPackageName, e.GoConstPrefix = true, "lycaon/internal/example", "example", new("ledger")
	out, err := renderGo(e)
	testutil.FailErr(t, "render untyped", err)
	for _, value := range e.Values {
		name, err := e.constName(value)
		testutil.FailErr(t, "const name", err)
		if !regexp.MustCompile(fmt.Sprintf(`(?m)^\t%s +%s$`, name, regexp.QuoteMeta(fmt.Sprintf("= %q", value.ID)))).Match(out) {
			t.Fatalf("constant %s missing:\n%s", name, out)
		}
	}
	if strings.Contains(string(out), "type "+e.Name) || strings.Contains(string(out), "func ") {
		t.Fatalf("untyped vocabulary rendered a type or function:\n%s", out)
	}
}

// A storage vocabulary may rename its Go type and store an empty value with
// an explicit constant; neither is open to a wire vocabulary.
func TestStorageVocabularyGoShapes(t *testing.T) {
	storage := func() EnumDef {
		return EnumDef{Name: "WatchState", GoPackage: "lycaon/internal/watch", GoType: "State", GoConstPrefix: new("State"),
			Values: []EnumValue{{ID: "", Go: "None"}, {ID: "live"}}}
	}
	e := storage()
	testutil.FailErr(t, "valid storage vocabulary", e.validate("WatchState.yaml"))
	e.goPackageName = "watch"
	out, err := renderGo(e)
	testutil.FailErr(t, "render", err)
	if !strings.Contains(string(out), "type State string") || !strings.Contains(string(out), `StateNone State = ""`) {
		t.Fatalf("renamed type or empty constant missing:\n%s", out)
	}
	for name, mutate := range map[string]func(*EnumDef){
		"wire go_type":        func(e *EnumDef) { e.GoPackage = "" },
		"wire untyped":        func(e *EnumDef) { e.GoPackage, e.GoType, e.GoUntyped = "", "", true },
		"empty id without go": func(e *EnumDef) { e.Values[0].Go = "" },
	} {
		t.Run(name, func(t *testing.T) {
			e := storage()
			mutate(&e)
			if err := e.validate("WatchState.yaml"); err == nil {
				t.Fatal("validate accepted")
			}
		})
	}
}

// Den group sets list exactly each group's values, and a storage vocabulary
// cannot declare them.
func TestTSGroupsExportEveryGroup(t *testing.T) {
	e := rankedFixture()
	e.TSGroups = &TSGroups{Path: "lycaon-den/src/api/ledger-state.generated.ts", TypeImport: "./types.ts"}
	testutil.FailErr(t, "valid ts_groups", e.validateTSGroups())
	out, err := renderTSGroups(e)
	testutil.FailErr(t, "render", err)
	for _, group := range e.groupNames() {
		members, err := e.groupValues(group)
		testutil.FailErr(t, "group values", err)
		if !strings.Contains(string(out), "LEDGER_STATE_"+strings.ToUpper(group)) {
			t.Fatalf("group %s missing:\n%s", group, out)
		}
		for _, value := range e.Values {
			listed := strings.Contains(string(out), fmt.Sprintf("%q,", value.ID))
			if listed != slices.ContainsFunc(members, func(m EnumValue) bool { return m.ID == value.ID }) {
				t.Fatalf("value %q listed=%v:\n%s", value.ID, listed, out)
			}
		}
	}
	e.GoPackage = "lycaon/internal/example"
	if e.validateTSGroups() == nil {
		t.Fatal("storage vocabulary accepted ts_groups")
	}
}

// Mutating a real generated CHECK region in lycaon/internal/db/schema.sql is
// refused by checkOutputs and restored byte-for-byte by regeneration.
func TestRealSchemaGeneratedCheckDriftIsCaughtAndRestored(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.FailErr(t, "resolve repo root", err)

	vocabDir := filepath.Join(repoRoot, "docs", "openapi", "vocab")
	enums, err := loadVocabDir(vocabDir)
	testutil.FailErr(t, "load real vocab enums", err)
	predicates, err := loadPredicates(filepath.Join(vocabDir, "predicates"), enums)
	testutil.FailErr(t, "load real vocab predicates", err)

	realSchemaPath := filepath.Join(repoRoot, "lycaon", "internal", "db", "schema.sql")
	realSchema, err := os.ReadFile(realSchemaPath)
	testutil.FailErr(t, "read real schema.sql", err)

	tmpRoot := t.TempDir()
	tmpSchemaPath := filepath.Join(tmpRoot, "lycaon", "internal", "db", "schema.sql")
	testutil.FailErr(t, "mkdir temp schema dir", os.MkdirAll(filepath.Dir(tmpSchemaPath), 0o750))
	testutil.FailErr(t, "write clean schema.sql copy", os.WriteFile(tmpSchemaPath, realSchema, 0o600))

	cleanOutputs, err := planSQLOutputs(tmpRoot, enums, predicates)
	testutil.FailErr(t, "plan SQL outputs on clean real schema.sql", err)
	if len(cleanOutputs) != 1 {
		t.Fatalf("expected 1 SQL output for schema.sql, got %d", len(cleanOutputs))
	}
	testutil.FailErr(t, "checkOutputs on clean real schema.sql", checkOutputs(cleanOutputs))

	// Programmatically locate a real generated SQL region in schema.sql and
	// replace its first quoted SQL literal without depending on indentation or order.
	lines := bytes.SplitAfter(realSchema, []byte("\n"))
	firstLiteral := regexp.MustCompile(`'[^']+'`)
	mutated := false
	for i := 0; i < len(lines); i++ {
		if !sqlRegionStart.MatchString(strings.TrimRight(string(lines[i]), "\n")) {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if sqlRegionEnd.MatchString(strings.TrimRight(string(lines[j]), "\n")) {
				break
			}
			if loc := firstLiteral.FindIndex(lines[j]); loc != nil {
				var replaced bytes.Buffer
				replaced.Write(lines[j][:loc[0]])
				replaced.WriteString("'__drift_member__'")
				replaced.Write(lines[j][loc[1]:])
				lines[j] = replaced.Bytes()
				mutated = true
				break
			}
		}
		if mutated {
			break
		}
	}
	if !mutated {
		t.Fatal("real schema.sql contains no generated SQL region with a quoted literal")
	}
	corruptedSchema := bytes.Join(lines, nil)
	testutil.FailErr(t, "write mutated schema.sql", os.WriteFile(tmpSchemaPath, corruptedSchema, 0o600))

	driftOutputs, err := planSQLOutputs(tmpRoot, enums, predicates)
	testutil.FailErr(t, "plan SQL outputs on mutated schema.sql", err)
	if err := checkOutputs(driftOutputs); err == nil {
		t.Fatal("checkOutputs accepted mutated WorkerStatus generated CHECK member in real schema.sql")
	}

	// Regenerating restores the exact original schema.sql bytes and passes checkOutputs.
	for _, out := range driftOutputs {
		testutil.FailErr(t, "write regenerated schema.sql", os.WriteFile(out.path, out.body, 0o600))
	}
	restored, err := os.ReadFile(tmpSchemaPath)
	testutil.FailErr(t, "read restored schema.sql", err)
	if !bytes.Equal(restored, realSchema) {
		t.Fatal("regenerated schema.sql did not restore the exact original bytes")
	}
	testutil.FailErr(t, "checkOutputs after regeneration", checkOutputs(driftOutputs))
}
