package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestRecordWritesProfileContractAndDefault(t *testing.T) {
	scopes := PathScopeRegistry{}

	// Omitted record_writes defaults to session and coordination.
	omitted, err := ParseToolProfile([]byte("id: default_writes\ntools:\n  command: sticky\n"), scopes)
	testutil.FailErr(t, "parse omitted record_writes", err)
	if omitted.RecordWrites != nil {
		t.Fatalf("omitted RecordWrites = %v, want nil", omitted.RecordWrites)
	}
	b := NewBoundary(Config{}, []ToolProfile{omitted})
	reach, ok := b.RecordsReach(context.Background(), "s1", "default_writes", nil, nil, recordrelations.Topology{SessionID: "s1"})
	if !ok {
		t.Fatal("RecordsReach returned !ok")
	}
	if !reach.AllowedWriteKind(recordrelations.SessionKind) || !reach.AllowedWriteKind(recordrelations.CoordinationKind) {
		t.Fatalf("default write kinds missing session/coordination: %v", reach.WriteKinds)
	}
	for _, k := range []recordrelations.Kind{recordrelations.RootKind, recordrelations.SandboxKind, recordrelations.ReviewKind} {
		if reach.AllowedWriteKind(k) {
			t.Fatalf("default write kinds unexpectedly allowed %s", k)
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

func TestReleasedV102OverlayTranslatesRetiredToolDenials(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "v1.0.2", "overlay_retired_denials.yaml"))
	testutil.FailErr(t, "read v1.0.2 overlay fixture", err)

	ov, err := ParseRecordsOverlay(raw)
	testutil.FailErr(t, "ParseRecordsOverlay", err)

	base, err := ParseToolProfile([]byte("id: worker_base\ntools:\n  command: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	narrowed, err := NarrowProfileRecords(base, ov)
	testutil.FailErr(t, "NarrowProfileRecords", err)

	if len(narrowed.RecordWrites) != 0 {
		t.Fatalf("v1.0.2 overlay denying delegate_dispatch/handoff_init/state_update left RecordWrites=%v, want empty", narrowed.RecordWrites)
	}

	// Verify a coordination-only denial narrows only coordination and keeps session.
	coordOnly, err := ParseRecordsOverlay([]byte("deny_tools:\n  - delegate_dispatch\n"))
	testutil.FailErr(t, "ParseRecordsOverlay coordOnly", err)
	narrowedCoord, err := NarrowProfileRecords(base, coordOnly)
	testutil.FailErr(t, "NarrowProfileRecords coordOnly", err)
	if !slices.Equal(narrowedCoord.RecordWrites, []recordrelations.Kind{recordrelations.SessionKind}) {
		t.Fatalf("coord-only denial RecordWrites = %v, want [session]", narrowedCoord.RecordWrites)
	}

	// Verify a non-retired tool denial does not narrow record_writes.
	nonRetired := TranslateRetiredToolDenials([]string{"read"}, func(string) (toolcontract.Retirement, bool) {
		return toolcontract.Retirement{}, false
	})
	if len(nonRetired) != 0 {
		t.Fatalf("non-retired tool narrowed %v, want empty", nonRetired)
	}
}

func TestRecordsOverlayCannotWiden(t *testing.T) {
	base, err := ParseToolProfile([]byte("id: narrow_base\nrecords: [session]\nrecord_writes: [session]\ntools:\n  command: sticky\n"), PathScopeRegistry{})
	testutil.FailErr(t, "ParseToolProfile", err)

	widenWrite, err := ParseRecordsOverlay([]byte("record_writes: [session, coordination]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	if _, err := NarrowProfileRecords(base, widenWrite); err == nil {
		t.Fatal("NarrowProfileRecords allowed overlay to add coordination to record_writes")
	}

	widenRead, err := ParseRecordsOverlay([]byte("records: [session, coordination]\n"))
	testutil.FailErr(t, "ParseRecordsOverlay", err)
	if _, err := NarrowProfileRecords(base, widenRead); err == nil {
		t.Fatal("NarrowProfileRecords allowed overlay to add coordination to records")
	}
}
