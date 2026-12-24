package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestRecordWritesProfileContractExplicitGrantsAndEmptyPersistence(t *testing.T) {
	scopes := PathScopeRegistry{}

	// Omitted record_writes is nil and confers NO write kinds (supersedes WD5 default).
	omitted, err := ParseToolProfile([]byte("id: omitted_writes\ntools:\n  command: sticky\n"), scopes)
	testutil.FailErr(t, "parse omitted record_writes", err)
	if omitted.RecordWrites != nil {
		t.Fatalf("omitted RecordWrites = %v, want nil", omitted.RecordWrites)
	}

	// Explicit empty record_writes: [] is non-nil empty and allows zero writes.
	empty, err := ParseToolProfile([]byte("id: empty_writes\nrecord_writes: []\ntools:\n  command: sticky\n"), scopes)
	testutil.FailErr(t, "parse empty record_writes", err)
	if empty.RecordWrites == nil || len(empty.RecordWrites) != 0 {
		t.Fatalf("empty RecordWrites = %#v, want non-nil empty slice", empty.RecordWrites)
	}

	// Explicit grant confers only declared kinds.
	granted, err := ParseToolProfile([]byte("id: explicit_writes\nrecord_writes: [session, coordination]\ntools:\n  command: sticky\n"), scopes)
	testutil.FailErr(t, "parse explicit record_writes", err)

	cloned := cloneToolProfiles([]ToolProfile{omitted, empty, granted})
	if cloned[0].RecordWrites != nil {
		t.Fatalf("cloned omitted RecordWrites = %#v, want nil", cloned[0].RecordWrites)
	}
	if cloned[1].RecordWrites == nil || len(cloned[1].RecordWrites) != 0 {
		t.Fatalf("cloned empty RecordWrites = %#v, want non-nil empty slice", cloned[1].RecordWrites)
	}

	rawJSON, err := json.Marshal(empty)
	testutil.FailErr(t, "json.Marshal empty", err)
	var restored ToolProfile
	testutil.FailErr(t, "json.Unmarshal empty", json.Unmarshal(rawJSON, &restored))
	if restored.RecordWrites == nil || len(restored.RecordWrites) != 0 {
		t.Fatalf("JSON round-tripped empty RecordWrites = %#v, want non-nil empty slice", restored.RecordWrites)
	}

	b := NewBoundary(Config{}, []ToolProfile{omitted, empty, granted})
	ctx := WithSessionID(context.Background(), "s1")
	for _, id := range []string{"omitted_writes", "empty_writes"} {
		frozenCtx, err := b.WithToolProfileSnapshot(ctx, id)
		testutil.FailErr(t, "WithToolProfileSnapshot "+id, err)
		reach, ok := b.RecordsReach(frozenCtx, "s1", id, nil, nil, recordrelations.Topology{SessionID: "s1"})
		if !ok {
			t.Fatalf("RecordsReach returned !ok for %s", id)
		}
		for _, k := range recordrelations.Kinds() {
			if reach.AllowedWriteKind(k) {
				t.Fatalf("profile %s without explicit write grant allowed %s", id, k)
			}
		}
	}

	reachGranted, ok := b.RecordsReach(ctx, "s1", "explicit_writes", nil, nil, recordrelations.Topology{SessionID: "s1"})
	if !ok || !reachGranted.AllowedWriteKind(recordrelations.SessionKind) || !reachGranted.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("explicit_writes reach = %+v, want session and coordination write kinds", reachGranted)
	}

	// Explicit record_writes outside records must fail at parse.
	invalid := []string{
		"id: bad_subset\nrecords: [session]\nrecord_writes: [coordination]\ntools:\n  command: sticky\n",
		"id: bad_kind\nrecord_writes: [custom]\ntools:\n  command: sticky\n",
		"id: bad_dup\nrecord_writes: [session, session]\ntools:\n  command: sticky\n",
	}
	for _, yml := range invalid {
		if _, err := ParseToolProfile([]byte(yml), scopes); err == nil {
			t.Errorf("ParseToolProfile accepted invalid record_writes YAML:\n%s", yml)
		}
	}
}

func TestReleasedV102OverlayGlobExpansionAndCatalogJoin(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	testutil.FailErr(t, "read v1.0.2 overlay fixture", err)

	ov, err := ParseRecordsOverlay(raw)
	testutil.FailErr(t, "ParseRecordsOverlay", err)

	base, err := ParseToolProfile([]byte("id: worker_base\nrecord_writes: [session, coordination]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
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
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") ||
		reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.release") ||
		reach.AllowedWriteOperation(recordrelations.CoordinationKind, "workers.insert") {
		t.Fatal("v1.0.2 overlay failed to withhold path_reservations.* and workers.insert")
	}
	if !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "deliveries.insert") ||
		!reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
		t.Fatal("v1.0.2 overlay unexpectedly removed deliveries.insert or shared_findings.insert")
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

// v1.0.2 loaded a profile whatever names it denied, so an installed one still
// loads, and its other denials hold.
func TestAnInstalledProfileLoadsWithAnUnknownDenial(t *testing.T) {
	profiles, err := LoadToolProfilesWithCatalog(packCatalog(t, map[string]string{
		"tools/profiles/custom.yaml": "id: custom\nrecord_writes: [coordination]\ntools:\n  command: true\ndeny_tools: [no_such_tool, no_such_*, pytest, task]\n",
	}))
	testutil.FailErr(t, "load profiles", err)
	if len(profiles) != 1 {
		t.Fatalf("profiles = %+v, want the installed one", profiles)
	}
	custom := profiles[0]
	if !custom.ToolDenied("no_such_tool") || !custom.ToolDenied("pytest") {
		t.Errorf("denials = %v", custom.DenyTools)
	}
	if !slices.Contains(custom.DenyRecordWriteOperations, "workers.insert") {
		t.Errorf("denied operations = %v, want those of task", custom.DenyRecordWriteOperations)
	}
}

func TestRecordsOverlayCannotWiden(t *testing.T) {
	base, err := ParseToolProfile([]byte("id: narrow_base\nrecords: [session, coordination]\nrecord_writes: [session]\nrecord_write_operations: [shared_findings.insert]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	// Adding coordination to record_writes (even though coordination is in records) must fail.
	widenWrite, err := ParseRecordsOverlay([]byte("record_writes: [session, coordination]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	if _, err := NarrowProfileRecords(base, widenWrite); err == nil {
		t.Fatal("NarrowProfileRecords allowed overlay to add coordination to record_writes")
	}

	widenRead, err := ParseRecordsOverlay([]byte("records: [session, coordination, root]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	if _, err := NarrowProfileRecords(base, widenRead); err == nil {
		t.Fatal("NarrowProfileRecords allowed overlay to add root to records")
	}
}
