package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestValidateGroupsRefusesMalformedDeclarations(t *testing.T) {
	declared := map[string]string{"open": "Still running."}
	cases := []struct {
		name string
		def  EnumDef
	}{
		{"group name not snake_case", EnumDef{Name: "Status", Groups: map[string]string{"Open": "Still running."}, Values: []EnumValue{{ID: "a", Groups: []string{"Open"}}}}},
		{"group without property", EnumDef{Name: "Status", Groups: map[string]string{"open": " "}, Values: []EnumValue{{ID: "a", Groups: []string{"open"}}}}},
		{"value names undeclared group", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a", Groups: []string{"open", "closed"}}}}},
		{"value names group twice", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a", Groups: []string{"open", "open"}}}}},
		{"group without values", EnumDef{Name: "Status", Groups: declared, Values: []EnumValue{{ID: "a"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.def.validateGroups(); err == nil {
				t.Fatal("validateGroups accepted a malformed declaration")
			}
		})
	}
}

func TestGroupValuesRefusesAnUndeclaredGroup(t *testing.T) {
	def := EnumDef{Name: "Status", Groups: map[string]string{"open": "Still running."}, Values: []EnumValue{{ID: "a", Groups: []string{"open"}}, {ID: "b"}}}
	if _, err := def.groupValues("closed"); err == nil {
		t.Fatal("groupValues accepted an undeclared group")
	}
	members, err := def.groupValues("open")
	if err != nil || len(members) != 1 || members[0].ID != "a" {
		t.Fatalf("groupValues(open) = %v, %v", members, err)
	}
}

func TestRenderVocabCatalogJSONEmitsValuesAndGroups(t *testing.T) {
	enums := []EnumDef{
		{
			Name:   "WorkerStatus",
			Groups: map[string]string{"executing": "Running.", "terminal": "Done."},
			Values: []EnumValue{
				{ID: "pending", Groups: []string{"executing"}},
				{ID: "complete", Groups: []string{"terminal"}},
				{ID: "canceled", Groups: []string{"terminal"}},
			},
		},
		{
			Name:   "PlainEnum",
			Values: []EnumValue{{ID: "alpha"}, {ID: "beta"}},
		},
	}
	raw, err := renderVocabCatalogJSON(enums)
	if err != nil {
		t.Fatalf("renderVocabCatalogJSON: %v", err)
	}
	var got wireVocabCatalogJSON
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal catalog json: %v", err)
	}
	ws := got.Vocabularies["WorkerStatus"]
	if !slices.Equal(ws.Values, []string{"pending", "complete", "canceled"}) {
		t.Fatalf("WorkerStatus values = %v", ws.Values)
	}
	if !slices.Equal(ws.Groups["terminal"], []string{"complete", "canceled"}) {
		t.Fatalf("WorkerStatus terminal = %v", ws.Groups["terminal"])
	}
	if !slices.Equal(ws.Groups["executing"], []string{"pending"}) {
		t.Fatalf("WorkerStatus executing = %v", ws.Groups["executing"])
	}
	pe := got.Vocabularies["PlainEnum"]
	if !slices.Equal(pe.Values, []string{"alpha", "beta"}) || len(pe.Groups) != 0 {
		t.Fatalf("PlainEnum = %+v", pe)
	}
}

func TestRenderGoUntypedEmitsGroupPredicates(t *testing.T) {
	def := EnumDef{
		Name:          "ManagedSecretOrigin",
		GoPackage:     "lycaon/internal/secretcap",
		OpenAPI:       true,
		GoUntyped:     true,
		GoConstPrefix: "Origin",
		Groups: map[string]string{
			"jar":             "Captured response jar.",
			"project_entered": "Entered for the project.",
		},
		Values: []EnumValue{
			{ID: "generated"},
			{ID: "settings_entered", Groups: []string{"project_entered"}},
			{ID: "cookie_jar", Groups: []string{"jar"}},
			{ID: "token_jar", Groups: []string{"jar"}},
		},
	}
	body, err := renderGo(def)
	if err != nil {
		t.Fatalf("renderGo untyped: %v", err)
	}
	got := string(body)
	for _, want := range []string{
		"func IsJarManagedSecretOrigin(v string) bool {",
		"case OriginCookieJar, OriginTokenJar:",
		"func IsProjectEnteredManagedSecretOrigin(v string) bool {",
		"case OriginSettingsEntered:",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in untyped generated output:\n%s", want, got)
		}
	}

	toolDef := EnumDef{
		Name:          "ProgressItemState",
		GoPackage:     "lycaon/internal/progress",
		GoUntyped:     true,
		GoConstPrefix: "ProgressState",
		ToolSchemas:   []string{"lycaon/config/packs/painted-wolf/platform/tools/schemas/update_progress.yaml"},
		Groups:        map[string]string{"initial": "A new row can start in this state."},
		Values: []EnumValue{
			{ID: "pending", Groups: []string{"initial"}},
			{ID: "done"},
			{ID: "optional", Groups: []string{"initial"}},
		},
	}
	toolBody, err := renderGo(toolDef)
	if err != nil {
		t.Fatalf("renderGo untyped tool schema: %v", err)
	}
	toolGot := string(toolBody)
	for _, want := range []string{
		"func IsInitialProgressItemState(v string) bool {",
		"case ProgressStatePending, ProgressStateOptional:",
	} {
		if !strings.Contains(toolGot, want) {
			t.Fatalf("missing %q in tool-schema untyped output:\n%s", want, toolGot)
		}
	}
}
