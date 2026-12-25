package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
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
	const start, stop, ahead = "workers.insert", "workers.stop", "workers.results_ahead"
	profiles := []struct {
		body string
		want []string
	}{
		{"tools:\n  command: sticky\n", nil},
		{"tools:\n  command: sticky\n  task: sticky\n", []string{start}},
		{"tools:\n  worker_*: sticky\n", []string{stop}},
		{"tools:\n  task: sticky\n  worker_cancel: sticky\nrecord_write_operations: [workers.results_ahead]\n", []string{start, ahead, stop}},
		{"tools:\n  task: sticky\n  worker_cancel: sticky\ndeny_tools: [task]\n", []string{stop}},
		{"tools:\n  task: sticky\n  worker_cancel: sticky\ndeny_record_write_operations: [workers.stop]\n", []string{start}},
	}
	granted := func(live ToolProfile, frozen *ToolProfile) []string {
		return slices.Sorted(maps.Keys(ProfileReach(live, frozen, nil, nil, recordrelations.Topology{}).WriteOperations))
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

func TestReleasedV102OverlayGlobExpansionAndCatalogJoin(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	testutil.FailErr(t, "read v1.0.2 overlay fixture", err)

	ov, err := ParseRecordsOverlay(raw)
	testutil.FailErr(t, "ParseRecordsOverlay", err)

	base, err := ParseToolProfile([]byte("id: worker_base\ntools:\n  command: sticky\n  record_finding: sticky\n  delegate_dispatch: sticky\n  complete_leg: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	// Fixture catalog declaring ReleasedTools directly on WriteOperation (no hand list):
	// path_reservations and deliveries, beside the compiled workers and shared_findings.
	catalog := append(slices.Clone(recordrelations.All()),
		recordrelations.Relation{
			Name: "path_reservations",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "path_reservations.reserve", ReleasedTools: []string{"handoff_reserve"}},
					{ID: "path_reservations.release", ReleasedTools: []string{"handoff_release", "handoff_release_all"}},
				},
			},
		},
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

	// v1.0.2 overlay expands handoff_* strictly against the frozen v1.0.2 inventory
	// and joins to validated catalog operation IDs: removes path_reservations.* and
	// workers.insert while retaining deliveries.insert and shared_findings.insert.
	narrowed, err := NarrowProfileRecordsWithCatalog(base, ov, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "NarrowProfileRecordsWithCatalog", err)
	wantDenied := []string{"path_reservations.release", "path_reservations.reserve", "workers.insert"}
	if !slices.Equal(narrowed.DenyRecordWriteOperations, wantDenied) {
		t.Fatalf("DenyRecordWriteOperations = %v, want %v", narrowed.DenyRecordWriteOperations, wantDenied)
	}

	// Frozen vs live reach: live profile cannot widen operations lost in frozen overlay snapshot.
	b := NewBoundary(Config{}, []ToolProfile{narrowed})
	ctx := WithSessionID(context.Background(), "s1")
	frozenCtx, err := b.WithToolProfileSnapshot(ctx, "worker_base")
	testutil.FailErr(t, "WithToolProfileSnapshot", err)
	b.SetProfileSource(func(context.Context, string) []ToolProfile { return []ToolProfile{base} })
	reach, ok := b.RecordsReach(frozenCtx, "s1", "worker_base", nil, nil, recordrelations.Topology{SessionID: "s1"})
	if !ok {
		t.Fatal("RecordsReach returned !ok")
	}
	if got := slices.Collect(maps.Keys(reach.WriteOperations)); !slices.Equal(got, []string{"shared_findings.insert"}) {
		t.Fatalf("frozen overlay leaves %v, want only shared_findings.insert", got)
	}
	if got := narrowed.writeOperations(catalog); !got["deliveries.insert"] || got["path_reservations.reserve"] || got["workers.insert"] {
		t.Fatalf("overlay leaves %v of the fixture catalog", got)
	}

	// Frozen v1.0.2 inventory excludes post-v1.0.2 preview tools from wildcard expansion.
	// Adding and retiring a preview contract (handoff_preview_v2) must leave handoff_*
	// wildcard expansion completely unchanged.
	v102Inv := toolcontract.ReleasedV102ToolInventory()
	if slices.Contains(v102Inv, "handoff_preview_v2") || slices.Contains(v102Inv, "instruct_worker") {
		t.Fatalf("ReleasedV102ToolInventory unexpectedly includes post-v1.0.2 tool")
	}
	withPreviewRetired := func(name string) (toolcontract.Retirement, bool) {
		if name == "handoff_preview_v2" {
			return toolcontract.Retirement{PermissionOperations: []string{"deliveries.insert"}}, true
		}
		return toolcontract.Retired(name)
	}
	beforePreview, _, err := TranslateReleasedSelectors([]string{"handoff_*"}, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors before preview retirement", err)
	afterPreview, _, err := TranslateReleasedSelectors([]string{"handoff_*"}, nil, catalog, withPreviewRetired)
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
	if _, _, err := recordrelations.ResolveReleasedToolOperations(catalog, nil, conflictLookup); err == nil {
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
	if _, _, err := recordrelations.ResolveReleasedToolOperations(unknownToolCat, nil, toolcontract.Retired); err == nil {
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
	gotMulti, _, err := TranslateReleasedSelectors([]string{"ask_user"}, nil, multiOpCat, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors multi-op", err)
	if !slices.Equal(gotMulti, []string{"user_questions.ask", "user_questions.ask_secret"}) {
		t.Fatalf("multi-op ask_user = %v, want [user_questions.ask user_questions.ask_secret]", gotMulti)
	}

	// Public successor "command" alone on an unmapped retired tool must fail closed.
	_, _, err = TranslateReleasedSelectors(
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

	// Unknown selector and unknown operation ID must fail closed.
	_, err = NarrowProfileRecords(base, RecordsOverlay{DenyTools: []string{"nonexistent_glob_*"}})
	if !errors.As(err, &transErr) || transErr.Reason != OverlayErrUnknownSelector {
		t.Fatalf("unknown glob err = %v, want *OverlayTranslationError(%s)", err, OverlayErrUnknownSelector)
	}
	if _, err := NarrowProfileRecords(base, RecordsOverlay{DenyRecordWriteOperations: []string{"speculative.unshipped_op"}}); err == nil {
		t.Fatal("NarrowProfileRecords accepted speculative unshipped operation ID")
	}
}

// Every command a profile's programs can run can be denied by its name, and a
// denied command takes no record write away.
func TestAProfileCanDenyEachCommand(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "command catalog", err)
	released := toolcontract.ReleasedV102ToolInventory()
	for _, command := range catalog.Commands {
		if slices.Contains(released, command.Name) {
			continue
		}
		operations, unknown, err := TranslateReleasedSelectors([]string{command.Name}, nil, nil, nil)
		if err != nil || len(operations) != 0 || len(unknown) != 0 {
			t.Errorf("deny %s = %v, unknown %v, %v", command.Name, operations, unknown, err)
		}
	}
}

// A denial that names nothing would deny nothing without a word, so the profile
// does not load.
func TestAnInstalledProfileNamesWhatItDenies(t *testing.T) {
	load := func(denied string) ([]ToolProfile, error) {
		return LoadToolProfilesWithCatalog(packCatalog(t, map[string]string{
			"tools/profiles/custom.yaml": "id: custom\ntools:\n  command: true\n  task: true\n  worker_cancel: true\ndeny_tools: [" + denied + "]\n",
		}))
	}
	for _, unknown := range []string{"no_such_tool", "no_such_*"} {
		_, err := load("pytest, " + unknown)
		var refused *OverlayTranslationError
		if !errors.As(err, &refused) || refused.Selector != unknown || refused.Reason != OverlayErrUnknownSelector {
			t.Errorf("deny %s = %v, want it named as unknown", unknown, err)
		}
	}
	profiles, err := load("pytest, task")
	testutil.FailErr(t, "load profiles", err)
	if len(profiles) != 1 || !profiles[0].ToolDenied("pytest") {
		t.Fatalf("profiles = %+v, want the installed one", profiles)
	}
	if got := slices.Collect(maps.Keys(profiles[0].WriteOperations())); !slices.Equal(got, []string{"workers.stop"}) {
		t.Errorf("writes = %v, want only the stop that worker_cancel stands for", got)
	}
}

// What an overlay lists and a profile does not have is not added, and the rest
// of the list still holds.
func TestRecordsOverlayOnlyNarrows(t *testing.T) {
	base, err := ParseToolProfile([]byte("id: narrow_base\nrecords: [session, coordination]\ntools:\n  task: sticky\n  worker_cancel: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)
	overlay, err := ParseRecordsOverlay([]byte("records: [coordination, root]\nrecord_write_operations: [workers.stop, shared_findings.insert]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	narrowed, err := NarrowProfileRecords(base, overlay)
	testutil.FailErr(t, "NarrowProfileRecords", err)
	if !slices.Equal(narrowed.Records, []recordrelations.Kind{recordrelations.CoordinationKind}) {
		t.Errorf("records = %v, want what both have", narrowed.Records)
	}
	if got := slices.Collect(maps.Keys(narrowed.WriteOperations())); !slices.Equal(got, []string{"workers.stop"}) {
		t.Errorf("writes = %v, want what both have", got)
	}
}
