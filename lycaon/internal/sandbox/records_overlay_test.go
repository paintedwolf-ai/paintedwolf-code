package sandbox

import (
	"context"

	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestReleasedV102SelectorExpansionAndCatalogJoin(t *testing.T) {
	base := ToolProfile{ID: "worker_base", RecordWriteOperations: []string{"workers.start", "path_reservations.reserve", "path_reservations.release", "deliveries.insert", "shared_findings.insert"}}
	// Fixture catalog declaring ReleasedTools directly on WriteOperation (no hand list):
	// path_reservations, deliveries, workers, and shared_findings.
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
		recordrelations.Relation{
			Name: "workers",
			Kind: recordrelations.CoordinationKind,
			Write: &recordrelations.WriteSpec{
				Operations: []recordrelations.WriteOperation{
					{ID: "workers.start", ReleasedTools: []string{"delegate_dispatch"}},
				},
			},
		},
	)

	// Released denials expand handoff_* strictly against the frozen v1.0.2 inventory
	// and joins to validated catalog operation IDs: removes path_reservations.* and
	// workers.start while retaining deliveries.insert and shared_findings.insert.
	denied, err := TranslateReleasedSelectors([]string{"delegate_dispatch", "delegate_status", "handoff_*"}, nil, catalog, toolcontract.Retired)
	testutil.FailErr(t, "TranslateReleasedSelectors", err)
	wantDenied := []string{"path_reservations.release", "path_reservations.reserve", "workers.start"}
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
		reach.WriteOperations["workers.start"] {
		t.Fatal("released denials failed to withhold path_reservations.* and workers.start")
	}
	if !reach.WriteOperations["deliveries.insert"] ||
		!reach.WriteOperations["shared_findings.insert"] {
		t.Fatal("released denials unexpectedly removed deliveries.insert or shared_findings.insert")
	}

	// Frozen v1.0.2 inventory excludes post-v1.0.2 preview tools from wildcard expansion.
	// Adding and retiring a preview contract (handoff_preview_v2) must leave handoff_*
	// wildcard expansion completely unchanged.
	v102Inv := toolcontract.ReleasedV102ToolInventory()
	if slices.Contains(v102Inv, "command") || slices.Contains(v102Inv, "instruct_worker") {
		t.Fatalf("ReleasedV102ToolInventory unexpectedly includes post-v1.0.2 tool")
	}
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

	// An unknown selector must fail closed.
	_, err = TranslateReleasedSelectors([]string{"nonexistent_glob_*"}, nil, catalog, toolcontract.Retired)
	if !errors.As(err, &transErr) || transErr.Reason != OverlayErrUnknownSelector {
		t.Fatalf("unknown glob err = %v, want *OverlayTranslationError(%s)", err, OverlayErrUnknownSelector)
	}
}
