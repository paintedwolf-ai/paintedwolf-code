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

func TestRenderGroupsTSEmitsOrderedGroupValueTuples(t *testing.T) {
	enums := []EnumDef{
		{
			Name:      "WatchRunStatus",
			GoPackage: "lycaon/internal/watch",
			OpenAPI:   true,
			Groups:    map[string]string{"unsettled": "Unsettled runs in ascending priority."},
			Values: []EnumValue{
				{ID: "pending", Groups: []string{"unsettled"}},
				{ID: "queued", Groups: []string{"unsettled"}},
				{ID: "running", Groups: []string{"unsettled"}},
				{ID: "waiting_for_owner", Groups: []string{"unsettled"}},
				{ID: "completed"},
			},
		},
	}
	raw, ok := renderGroupsTS(enums)
	if !ok {
		t.Fatal("renderGroupsTS returned ok=false")
	}
	want := "export const WATCH_RUN_STATUS_UNSETTLED_VALUES = [\n  \"pending\",\n  \"queued\",\n  \"running\",\n  \"waiting_for_owner\",\n] as const satisfies readonly WatchRunStatus[];"
	if !strings.Contains(string(raw), want) {
		t.Fatalf("renderGroupsTS missing ordered tuple %q in:\n%s", want, string(raw))
	}
}
