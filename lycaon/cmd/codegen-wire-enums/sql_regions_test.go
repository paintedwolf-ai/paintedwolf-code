package main

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
	out, regions, err := renderSQLRegions(enums, []byte(source))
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
	again, _, err := renderSQLRegions(enums, out)
	testutil.FailErr(t, "render rendered regions", err)
	if string(again) != string(out) {
		t.Fatalf("rendering is not stable:\n%s\n---\n%s", out, again)
	}
	plain, regions, err := renderSQLRegions(enums, []byte("SELECT 1;\n"))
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
		if _, _, err := renderSQLRegions(enums, []byte(source)); err == nil {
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
	e.GoConstPrefix = e.Name
	body, err := renderGo(e)
	testutil.FailErr(t, "renderGo", err)
	s := string(body)
	for _, group := range e.groupNames() {
		exported := snakeToExported(group)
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
