package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A profile has the writes that stand for its tools and those it names. Neither
// a frozen copy nor a live one adds to the other, also after it was stored.
func TestAProfileGrantsTheWritesOfItsTools(t *testing.T) {
	parse := func(body string) ToolProfile {
		t.Helper()
		p, err := ParseToolProfile([]byte("id: custom\n"+body), PathScopeRegistry{})
		testutil.FailErr(t, "parse "+body, err)
		raw, err := json.Marshal(p)
		testutil.FailErr(t, "store "+body, err)
		var stored ToolProfile
		testutil.FailErr(t, "read "+body, json.Unmarshal(raw, &stored))
		return cloneToolProfiles([]ToolProfile{stored})[0]
	}
	const instruct, start, stop, ahead = "instructions.insert", "workers.insert", "workers.stop", "workers.results_ahead"
	profiles := []struct {
		body string
		want []string
	}{
		{"tools:\n  command: sticky\n", nil},
		{"tools:\n  command: sticky\n  task: sticky\n", []string{instruct, start}},
		{"tools:\n  worker_*: sticky\n", []string{stop}},
		{"tools:\n  task: sticky\n  worker_cancel: sticky\nrecord_write_operations: [workers.results_ahead]\n", []string{instruct, start, ahead, stop}},
		{"tools:\n  task: sticky\n  worker_cancel: sticky\ndeny_tools: [task]\n", []string{stop}},
	}
	granted := func(live ToolProfile, frozen *ToolProfile) []string {
		return slices.Sorted(maps.Keys(ProfileReach(live, frozen, recordrelations.Topology{}).WriteOperations))
	}
	for _, live := range profiles {
		if got := granted(parse(live.body), nil); !slices.Equal(got, live.want) {
			t.Errorf("%s grants %v, want %v", live.body, got, live.want)
		}
		for _, frozen := range profiles {
			pinned := parse(frozen.body)
			want := slices.DeleteFunc(slices.Clone(live.want), func(op string) bool { return !slices.Contains(frozen.want, op) })
			if got := granted(parse(live.body), &pinned); !slices.Equal(got, want) {
				t.Errorf("%s frozen as %s grants %v, want %v", live.body, frozen.body, got, want)
			}
		}
	}
	if _, err := ParseToolProfile([]byte("id: custom\nrecord_write_operations: [workers.unknown]\n"), PathScopeRegistry{}); err == nil {
		t.Error("a profile may grant an operation that no relation has")
	}
}

func TestReleasedV102SelectorExpansionAndCatalogJoin(t *testing.T) {
	base := ToolProfile{ID: "worker_base", RecordWriteOperations: []string{"workers.insert", "path_reservations.reserve", "path_reservations.release", "deliveries.insert", "shared_findings.insert"}}
	// Fixture catalog declaring ReleasedTools directly on WriteOperation (no hand list):
	// path_reservations, deliveries, workers, and shared_findings.
	catalog := append(slices.Clone(recordrelations.All()),
		recordrelations.Relation{
			Name: "deliveries",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "deliveries.insert", ReleasedTools: []string{"complete_leg"}},
				},
			},
		},
	)

	// Released denials expand handoff_* strictly against the frozen v1.0.2 inventory
	// and joins to validated catalog operation IDs: removes path_reservations.* and
	// what starts and continues a worker while retaining deliveries.insert and shared_findings.insert.
	denied, err := TranslateReleasedSelectors([]string{"delegate_dispatch", "delegate_status", "handoff_*"}, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors", err)
	wantDenied := []string{"instructions.insert", "path_reservations.release", "path_reservations.reserve", "workers.insert"}
	if !slices.Equal(denied, wantDenied) {
		t.Fatalf("denied operations = %v, want %v", denied, wantDenied)
	}
	narrowed := base
	narrowed.DenyRecordWriteOperations = denied

	// Frozen vs live reach: live profile cannot widen operations lost in the frozen snapshot.
	b := NewBoundary(Config{}, []ToolProfile{narrowed})
	ctx := WithSessionID(context.Background(), "s1")
	frozenCtx, err := b.WithToolProfileSnapshot(ctx, "worker_base")
	testutil.FailErr(t, "WithToolProfileSnapshot", err)
	b.SetProfileSource(func(context.Context, string) []ToolProfile { return []ToolProfile{base} })
	reach, ok := b.ProfileRecordsReach(frozenCtx, "s1", "worker_base", recordrelations.Topology{SessionID: "s1"})
	if !ok {
		t.Fatal("RecordsReach returned !ok")
	}
	if reach.WriteOperations["path_reservations.reserve"] ||
		reach.WriteOperations["path_reservations.release"] ||
		reach.WriteOperations["workers.insert"] {
		t.Fatal("released denials failed to withhold path_reservations.* and workers.insert")
	}
	if !reach.WriteOperations["deliveries.insert"] ||
		!reach.WriteOperations["shared_findings.insert"] {
		t.Fatal("released denials unexpectedly removed deliveries.insert or shared_findings.insert")
	}

	// Frozen v1.0.2 inventory excludes post-v1.0.2 preview tools from wildcard expansion.
	// Adding and retiring a preview contract (handoff_preview_v2) must leave handoff_*
	// wildcard expansion completely unchanged.
	withPreviewRetired := func(name string) (toolcontract.Retirement, bool) {
		if name == "handoff_preview_v2" {
			return toolcontract.Retirement{PermissionOperations: []string{"deliveries.insert"}}, true
		}
		return toolcontract.Retired(name)
	}
	beforePreview, err := TranslateReleasedSelectors([]string{"handoff_*"}, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors before preview retirement", err)
	afterPreview, err := TranslateReleasedSelectors([]string{"handoff_*"}, nil, catalog, withPreviewRetired)
	testutil.FailErr(t, "TranslateReleasedSelectors after preview retirement", err)
	if !slices.Equal(beforePreview, afterPreview) {
		t.Fatalf("retiring preview tool changed handoff_* expansion: before=%v after=%v", beforePreview, afterPreview)
	}

	// Conflicting catalog released_tools vs retirement permission_operations is rejected.
	conflictLookup := func(name string) (toolcontract.Retirement, bool) {
		if name == "handoff_reserve" {
			return toolcontract.Retirement{PermissionOperations: []string{"deliveries.insert"}}, true
		}
		return toolcontract.Retired(name)
	}
	if _, err := recordrelations.ResolveReleasedToolOperations(catalog, nil, conflictLookup); err == nil {
		t.Fatal("ResolveReleasedToolOperations accepted conflicting released_tools vs retirement mapping")
	}

	// Unknown released tool name in ReleasedTools is rejected at closure.
	unknownToolCat := []recordrelations.Relation{{
		Name: "bad_rel",
		Kind: recordrelations.CoordinationKind,
		Write: &recordrelations.WriteSpec{
			Operations: []recordrelations.WriteOperation{{
				ID:            "bad_rel.insert",
				ReleasedTools: []string{"not_a_v102_tool"},
			}},
		},
	}}
	if _, err := recordrelations.ResolveReleasedToolOperations(unknownToolCat, nil, toolcontract.Retired); err == nil {
		t.Fatal("ResolveReleasedToolOperations accepted unknown released_tools name")
	}

	// Intentional multi-operation successor (ask_user -> ask + ask_secret) is preserved.
	multiOpCat := []recordrelations.Relation{{
		Name: "user_questions",
		Kind: recordrelations.SessionKind,
		Write: &recordrelations.WriteSpec{
			Operations: []recordrelations.WriteOperation{
				{ID: "user_questions.ask", ReleasedTools: []string{"ask_user"}},
				{ID: "user_questions.ask_secret", ReleasedTools: []string{"ask_user"}},
			},
		},
	}}
	gotMulti, err := TranslateReleasedSelectors([]string{"ask_user"}, nil, multiOpCat, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors multi-op", err)
	if !slices.Equal(gotMulti, []string{"user_questions.ask", "user_questions.ask_secret"}) {
		t.Fatalf("multi-op ask_user = %v, want [user_questions.ask user_questions.ask_secret]", gotMulti)
	}

	// Public successor "command" alone on an unmapped retired tool must fail closed.
	_, err = TranslateReleasedSelectors(
		[]string{"legacy_unmapped_tool"},
		append(toolcontract.ReleasedV102ToolInventory(), "legacy_unmapped_tool"),
		catalog,
		func(name string) (toolcontract.Retirement, bool) {
			if name == "legacy_unmapped_tool" {
				return toolcontract.Retirement{Successors: []string{"command"}}, true
			}
			return toolcontract.Retirement{}, false
		},
	)
	var transErr *OverlayTranslationError
	if !errors.As(err, &transErr) || transErr.Reason != OverlayErrMissingSuccessor {
		t.Fatalf("unmapped command successor err = %v, want *OverlayTranslationError(%s)", err, OverlayErrMissingSuccessor)
	}

	// Denials of a program, a live tool, an MCP tool or a retired operation carry
	// no record write.
	none, err := TranslateReleasedSelectors([]string{"pytest", "command", "mcp_docs_*", "code_rewrite", "survey_*"}, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "translate other denials", err)
	if len(none) != 0 {
		t.Fatalf("other denials name the record writes %v", none)
	}
}

// Every tool shipped in v1.0.2 must translate when denied without falling away
// silently or failing with missing_permission_successor. Each named predecessor
// must carry its exact semantic mapping in both directions (denial and grant);
// tools whose feature is gone or that wrote nothing translate to nothing.
func TestEveryReleasedV102ToolTranslatesWhenDenied(t *testing.T) {
	for _, tool := range toolcontract.ReleasedV102ToolInventory() {
		if _, err := TranslateReleasedSelectors([]string{tool}, nil, nil, nil); err != nil {
			t.Errorf("released v1.0.2 tool %q failed denial translation: %v", tool, err)
		}
	}
	wantByTool := map[string][]string{
		"delegate_dispatch":           {"instructions.insert", "workers.insert"},
		"delegate_decompose":          {"blueprint_plans.insert"},
		"request_budget":              nil,
		"extend_worker_budget":        nil,
		"decline_worker_budget":       nil,
		"plan_append_review_evidence": nil,
		"parse_decomposition":         nil,
		"parse_delegation_plan":       nil,
		"delegate_init":               nil,
	}
	for tool, want := range wantByTool {
		gotDenied, err := TranslateReleasedSelectors([]string{tool}, nil, nil, nil)
		testutil.FailErr(t, "TranslateReleasedSelectors("+tool+")", err)
		if !slices.Equal(gotDenied, want) {
			t.Errorf("denied %q = %v, want %v", tool, gotDenied, want)
		}

		p, err := ParseToolProfile([]byte("id: custom\ntools:\n  "+tool+": sticky\n"), PathScopeRegistry{})
		testutil.FailErr(t, "ParseToolProfile grant "+tool, err)
		gotGranted := slices.Sorted(maps.Keys(ProfileReach(p, nil, recordrelations.Topology{}).WriteOperations))
		if !slices.Equal(gotGranted, want) {
			t.Errorf("granted %q = %v, want %v", tool, gotGranted, want)
		}
		if p.Tools[tool] {
			t.Errorf("granted retired tool %q remained in profile.Tools", tool)
		}
		if len(want) == 0 && !recordrelations.RetiredNoEffect(tool) {
			t.Errorf("tool %q translates to nothing but is not declared in retired_no_effect", tool)
		}
	}
}
