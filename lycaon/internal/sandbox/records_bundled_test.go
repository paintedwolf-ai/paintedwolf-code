package sandbox

import (
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestBundledRecordsReach(t *testing.T) {
	profiles, err := LoadToolProfiles()
	if err != nil || len(profiles) == 0 {
		t.Fatalf("load bundled profiles: %v, count %d", err, len(profiles))
	}
	b := NewBoundary(Config{}, profiles)
	if _, ok := b.ProfileRecordsReach(t.Context(), "chat", "missing", recordrelations.CommandScopeUnscoped, recordrelations.Topology{}); ok {
		t.Fatal("unreadable profile granted record access")
	}
	external, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
	testutil.FailErr(t, "build external execution effect", err)
	for _, profile := range profiles {
		t.Run(profile.ID, func(t *testing.T) {
			ctx, err := b.WithToolProfileSnapshot(WithSessionID(t.Context(), "chat"), profile.ID)
			testutil.FailErr(t, "pin bundled profile", err)
			if _, ok := b.ProfileRecordsReach(ctx, "other", profile.ID, recordrelations.CommandScopeUnscoped, recordrelations.Topology{}); ok {
				t.Fatal("profile pinned to another chat granted access")
			}
			for _, worker := range []bool{false, true} {
				top := recordrelations.Topology{SessionID: "chat", VisibleRoots: map[string]bool{"visible": true}}
				if worker {
					top.IsWorker, top.WorkerID, top.LegID = true, "worker", "leg"
				} else {
					top.ChildWorkerSessions = map[string]string{"worker": "child"}
				}
				reach, ok := b.ProfileRecordsReach(ctx, "chat", profile.ID, recordrelations.CommandScopeUnscoped, top)
				if !ok {
					t.Fatalf("worker=%t: cannot read bundled profile", worker)
				}
				for kind := range recordrelations.AllKinds() {
					want := profile.Records == nil || slices.Contains(profile.Records, kind)
					if reach.AllowedKind(kind) != want {
						t.Errorf("worker=%t: kind %s, want allowed=%t", worker, kind, want)
					}
				}
				scoped := profile.CommandScope == recordrelations.CommandScopeRecords
				for _, read := range []struct {
					name string
					root bool
					want bool
				}{
					{"observations", false, true},
					{"processes", false, profile.Records == nil || slices.Contains(profile.Records, recordrelations.SandboxKind)},
					{"command_results", false, profile.CommandEffects.Allows(external)},
					{"endpoint_readiness", false, true},
					{"scan_totals", true, true},
					{"definitions", true, !scoped},
				} {
					if allowed, why := reach.CanReadObject(read.name, read.root); allowed != read.want {
						t.Errorf("worker=%t: %s allowed=%t, reason %v", worker, read.name, allowed, why)
					}
				}
				if (reach.CheckWidening(recordrelations.Observations, "project") != nil) != worker {
					t.Errorf("worker=%t: wrong project scope", worker)
				}
				checkObservationRows(t, reach, worker)
			}
		})
	}
}

func checkObservationRows(t *testing.T, reach recordrelations.Reach, worker bool) {
	t.Helper()
	meta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	row := func(session, id, root string) recordrelations.ReadRow {
		values := make([]any, len(meta.Columns))
		values[slices.Index(meta.Columns, "session_id")] = session
		values[slices.Index(meta.Columns, "worker_id")] = id
		values[slices.Index(meta.Columns, "leg_id")] = "leg"
		values[slices.Index(meta.Columns, "root_id")] = root
		return recordrelations.ReadRow{Values: values}
	}
	rows := []recordrelations.ReadRow{
		row("chat", "other", "visible"), row("child", "worker", "visible"),
		row("chat", "worker", "visible"), row("other", "worker", "visible"),
		row("chat", "worker", "hidden"), row("chat", "", "hidden"), row("chat", "", "visible"),
	}
	got, _ := reach.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, "")
	want := []recordrelations.ReadRow{rows[1], rows[6]}
	if worker {
		want = []recordrelations.ReadRow{rows[2], rows[6]}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("worker=%t: visible observations %v, want %v", worker, got, want)
	}
}
