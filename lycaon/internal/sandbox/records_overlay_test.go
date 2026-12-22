package sandbox

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestRecordWritesProfileContractEmptyVsOmittedPersistence(t *testing.T) {
	scopes := PathScopeRegistry{}

	// Omitted record_writes is nil and defaults to session + coordination.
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

	// Empty vs omitted must survive cloneToolProfiles, JSON round-trip, and frozen snapshots.
	cloned := cloneToolProfiles([]ToolProfile{omitted, empty})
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

	b := NewBoundary(Config{}, []ToolProfile{omitted, empty})
	ctx := WithSessionID(context.Background(), "s1")
	frozenEmptyCtx, err := b.WithToolProfileSnapshot(ctx, "empty_writes")
	testutil.FailErr(t, "WithToolProfileSnapshot empty", err)
	reachEmpty, ok := b.RecordsReach(frozenEmptyCtx, "s1", "empty_writes", nil, nil, recordrelations.Topology{SessionID: "s1"})
	if !ok {
		t.Fatal("RecordsReach returned !ok for empty_writes")
	}
	for _, k := range recordrelations.Kinds {
		if reachEmpty.AllowedWriteKind(k) {
			t.Fatalf("explicit empty record_writes allowed %s", k)
		}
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

func TestReleasedV102OverlayAndFrozenLiveReach(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	testutil.FailErr(t, "read v1.0.2 overlay fixture", err)

	ov, err := ParseRecordsOverlay(raw)
	testutil.FailErr(t, "ParseRecordsOverlay", err)

	base, err := ParseToolProfile([]byte("id: worker_base\ntools:\n  command: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	// Shipped v1.0.2 denial: delegate_dispatch (-> task, owner workers -> coordination)
	// narrows coordination, while delegate_status (-> pack_board, read-only) narrows nothing.
	narrowed, err := NarrowProfileRecords(base, ov)
	testutil.FailErr(t, "NarrowProfileRecords", err)
	if !slices.Equal(narrowed.RecordWrites, []recordrelations.Kind{recordrelations.SessionKind}) {
		t.Fatalf("v1.0.2 overlay RecordWrites = %v, want [session]", narrowed.RecordWrites)
	}

	// Unrelated denial (read -> command) narrows nothing and preserves nil default.
	unrelatedOv, err := ParseRecordsOverlay([]byte("deny_tools:\n  - read\n"))
	testutil.FailErr(t, "ParseRecordsOverlay unrelated", err)
	unrelated, err := NarrowProfileRecords(base, unrelatedOv)
	testutil.FailErr(t, "NarrowProfileRecords unrelated", err)
	if unrelated.RecordWrites != nil {
		t.Fatalf("unrelated denial changed RecordWrites to %v, want nil (default)", unrelated.RecordWrites)
	}

	// Frozen vs live reach: if frozen profile was narrowed by v1.0.2 overlay,
	// live profile cannot widen coordination back in.
	b := NewBoundary(Config{}, []ToolProfile{narrowed})
	ctx := WithSessionID(context.Background(), "s1")
	frozenCtx, err := b.WithToolProfileSnapshot(ctx, "worker_base")
	testutil.FailErr(t, "WithToolProfileSnapshot", err)
	b.SetProfileSource(func(context.Context, string) []ToolProfile { return []ToolProfile{base} })
	reach, ok := b.RecordsReach(frozenCtx, "s1", "worker_base", nil, nil, recordrelations.Topology{SessionID: "s1"})
	if !ok {
		t.Fatal("RecordsReach returned !ok")
	}
	if reach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatal("live profile widened coordination write kind lost in frozen v1.0.2 overlay snapshot")
	}
	if !reach.AllowedWriteKind(recordrelations.SessionKind) {
		t.Fatal("session write kind should remain allowed")
	}

	// Non-retired tool denial narrows nothing.
	if got := TranslateRetiredToolDenials([]string{"task"}, func(string) (toolcontract.Retirement, bool) {
		return toolcontract.Retirement{}, false
	}); len(got) != 0 {
		t.Fatalf("non-retired tool narrowed %v, want empty", got)
	}
}

func TestRecordsOverlayCannotWiden(t *testing.T) {
	base, err := ParseToolProfile([]byte("id: narrow_base\nrecords: [session, coordination]\nrecord_writes: [session]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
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
