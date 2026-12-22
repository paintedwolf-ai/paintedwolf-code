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
		for _, k := range recordrelations.Kinds {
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

func TestReleasedV102OverlayGlobExpansionAndOperationParity(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	testutil.FailErr(t, "read v1.0.2 overlay fixture", err)

	ov, err := ParseRecordsOverlay(raw)
	testutil.FailErr(t, "ParseRecordsOverlay", err)

	base, err := ParseToolProfile([]byte("id: worker_base\nrecord_writes: [session, coordination]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	// v1.0.2 overlay denies delegate_dispatch (-> workers.start), delegate_status (read-only),
	// and handoff_* (-> path_reservations.reserve, path_reservations.release) while retaining
	// coordination kind and independently granted deliveries.insert and shared_findings.insert.
	narrowed, err := NarrowProfileRecords(base, ov)
	testutil.FailErr(t, "NarrowProfileRecords", err)
	wantDenied := []string{"path_reservations.release", "path_reservations.reserve", "workers.start"}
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
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.reserve") {
		t.Fatal("handoff_* denial failed to remove path_reservations.reserve")
	}
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "path_reservations.release") {
		t.Fatal("handoff_* denial failed to remove path_reservations.release")
	}
	if reach.AllowedWriteOperation(recordrelations.CoordinationKind, "workers.start") {
		t.Fatal("delegate_dispatch denial failed to remove workers.start")
	}
	if !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "deliveries.insert") {
		t.Fatal("handoff_* denial unexpectedly removed deliveries.insert")
	}
	if !reach.AllowedWriteOperation(recordrelations.CoordinationKind, "shared_findings.insert") {
		t.Fatal("handoff_* denial unexpectedly removed shared_findings.insert")
	}

	// Public successor "command" alone on an unmapped retired tool must fail closed
	// with an actionable typed *OverlayTranslationError.
	_, err = TranslateReleasedSelectors(
		[]string{"legacy_unmapped_tool"},
		[]string{"legacy_unmapped_tool"},
		func(name string) (toolcontract.Retirement, bool) {
			if name == "legacy_unmapped_tool" {
				return toolcontract.Retirement{Successors: []string{"command"}}, true
			}
			return toolcontract.Retirement{}, false
		},
		func(string) ([]string, bool) { return nil, false },
	)
	var transErr *OverlayTranslationError
	if !errors.As(err, &transErr) || transErr.Reason != OverlayErrMissingSuccessor {
		t.Fatalf("unmapped command successor err = %v, want *OverlayTranslationError(%s)", err, OverlayErrMissingSuccessor)
	}
}

func TestRecordsOverlayCannotWiden(t *testing.T) {
	base, err := ParseToolProfile([]byte("id: narrow_base\nrecords: [session, coordination]\nrecord_writes: [session]\nrecord_write_operations: [held_calls.stop]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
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

	widenOp, err := ParseRecordsOverlay([]byte("record_write_operations: [held_calls.stop, user_questions.ask]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	if _, err := NarrowProfileRecords(base, widenOp); err == nil {
		t.Fatal("NarrowProfileRecords allowed overlay to add operation outside base allowlist")
	}
}
