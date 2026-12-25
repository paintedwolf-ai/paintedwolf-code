package extpacks

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A project's skill is loaded, with a warning of exactly the names it needs
// that no session can have.
func TestUnknownSkillNeedsAreWarnedOf(t *testing.T) {
	manifest, err := nativemanifest.Load()
	testutil.FailErr(t, "load the tool manifest", err)
	var tables []string
	for _, table := range recordrelations.QueryTables() {
		tables = append(tables, table.Name)
	}
	ambiguous := ""
	for _, rel := range recordrelations.All() {
		if !recordrelations.IsQueryTable(string(rel.Name)) {
			ambiguous = string(rel.Name)
		}
	}
	if ambiguous == "" {
		t.Fatal("no table name is shared by both kinds of database")
	}
	tools := append(manifest.AllTools(), "mcp_example_search")
	const noTool, noTable = "no_such_tool", "no_such_table"
	for name, tc := range map[string]struct {
		tools, tables []string
		unknown       []string
	}{
		"nothing declared":       {},
		"all known":              {tools: tools, tables: tables},
		"unknown tool":           {tools: append([]string{noTool}, tools...), unknown: []string{noTool}},
		"unknown table":          {tables: append([]string{noTable}, tables...), unknown: []string{noTable}},
		"both unknown":           {tools: []string{noTool}, tables: []string{noTable}, unknown: []string{noTool, noTable}},
		"table of two databases": {tables: []string{ambiguous}, unknown: []string{ambiguous}},
		"a table as a tool":      {tools: tables[:1], unknown: tables[:1]},
	} {
		t.Run(name, func(t *testing.T) {
			project := skills.Skill{Name: "example", UnitID: "skills/example", Project: true, UserProvided: true, Metadata: map[string]string{
				"paintedwolf.any_of_tools":     strings.Join(tc.tools, ", "),
				"paintedwolf.any_of_relations": strings.Join(tc.tables, ", "),
			}}
			loaded, diags := CombineSkills(nil, nil, []skills.Skill{project}, nil)
			if len(loaded) != 1 {
				t.Fatalf("loaded %d skills, want the one of the project", len(loaded))
			}
			if len(tc.unknown) == 0 {
				if len(diags) != 0 {
					t.Fatalf("known names are reported: %+v", diags)
				}
				return
			}
			if len(diags) != 1 || diags[0].Code != DiagSkillNeedUnknown || diags[0].UnitID != project.UnitID || SeverityForCode(diags[0].Code) != SeverityWarning {
				t.Fatalf("diagnostics %+v, want one warning for %s", diags, project.UnitID)
			}
			for _, name := range tc.unknown {
				if !strings.Contains(diags[0].Message, `"`+name+`"`) {
					t.Errorf("%q does not name %q", diags[0].Message, name)
				}
			}
		})
	}
}
