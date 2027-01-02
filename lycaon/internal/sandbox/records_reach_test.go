package sandbox

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestProfileRecordsContractValidation(t *testing.T) {
	scopes := PathScopeRegistry{}
	// Omitted records means all 5 kinds.
	p, err := ParseToolProfile([]byte("id: full\ntools:\n  command: sticky\n"), scopes)
	if err != nil {
		t.Fatalf("parse full profile: %v", err)
	}
	if p.Records != nil || p.CommandScope != recordrelations.CommandScopeUnscoped {
		t.Fatalf("full profile records=%v scope=%q", p.Records, p.CommandScope)
	}

	// Narrowed profile with command_scope: records and root_relations: [scans].
	narrow, err := ParseToolProfile([]byte("id: narrow\nrecords: [session, root, coordination, review]\ncommand_scope: records\nroot_relations: [scans]\ntools:\n  command: sticky\n"), scopes)
	if err != nil {
		t.Fatalf("parse narrow profile: %v", err)
	}
	if len(narrow.Records) != 4 || narrow.CommandScope != recordrelations.CommandScopeRecords || !slices.Equal(narrow.RootRelations, []string{"scans"}) {
		t.Fatalf("narrow profile = %+v", narrow)
	}

	// Invalid 6th kind, duplicate kind, invalid command_scope, root_relations without records scope, unknown owner.
	invalid := []string{
		"id: bad_kind\nrecords: [session, custom_sixth]\n",
		"id: dup_kind\nrecords: [session, session]\n",
		"id: bad_scope\ncommand_scope: custom\n",
		"id: root_without_scope\nroot_relations: [scans]\n",
		"id: bad_owner\ncommand_scope: records\nroot_relations: [nonexistent_owner]\n",
	}
	for _, yml := range invalid {
		if _, err := ParseToolProfile([]byte(yml), scopes); err == nil {
			t.Errorf("ParseToolProfile accepted invalid YAML:\n%s", yml)
		}
	}
}

func TestWebResearchBundledProfileRecordsContract(t *testing.T) {
	profiles, err := LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	var found *ToolProfile
	for i := range profiles {
		if profiles[i].ID == "web_research" {
			found = &profiles[i]
			break
		}
	}
	if found == nil {
		t.Fatal("web_research profile not found")
	}
	wantRecords := []recordrelations.Kind{
		recordrelations.SessionKind,
		recordrelations.RootKind,
		recordrelations.CoordinationKind,
		recordrelations.ReviewKind,
	}
	if !slices.Equal(found.Records, wantRecords) {
		t.Fatalf("web_research.Records = %v, want %v", found.Records, wantRecords)
	}
	if found.CommandScope != recordrelations.CommandScopeRecords {
		t.Fatalf("web_research.CommandScope = %q, want %q", found.CommandScope, recordrelations.CommandScopeRecords)
	}
	if !slices.Equal(found.RootRelations, []string{"scans"}) {
		t.Fatalf("web_research.RootRelations = %v, want [scans]", found.RootRelations)
	}

	// Boundary.ProfileRecordsReach must deny sandbox (except endpoint_readiness via loopback_probe),
	// deny command_results, allow scans on root DB, and deny definitions on root DB.
	b := NewBoundary(Config{}, profiles)
	reach, ok := b.ProfileRecordsReach(context.Background(), "s1", "web_research", recordrelations.Topology{IsWorker: true})
	if !ok {
		t.Fatal("ProfileRecordsReach returned !ok for web_research")
	}
	if reach.AllowedKind(recordrelations.SandboxKind) {
		t.Fatal("web_research must not allow sandbox kind")
	}
	if allowed, _ := reach.CanReadObject("endpoint_readiness", false); !allowed {
		t.Fatal("web_research must allow endpoint_readiness via loopback_probe")
	}
	if allowed, _ := reach.CanReadObject("processes", false); allowed {
		t.Fatal("web_research must withhold processes")
	}
	if allowed, _ := reach.CanReadObject("command_results", false); allowed {
		t.Fatal("web_research must withhold command_results")
	}
	if allowed, _ := reach.CanReadObject("scan_totals", true); !allowed {
		t.Fatal("web_research must allow scan_totals on root DB")
	}
	if allowed, _ := reach.CanReadObject("definitions", true); allowed {
		t.Fatal("web_research must withhold definitions on root DB")
	}
}

func TestCoordinationUsesTheInvokingProfileAndTheNextWorkersOwnProfile(t *testing.T) {
	for _, callerThen := range []bool{false, true} {
		for _, callerNow := range []bool{false, true} {
			for _, workerNow := range []bool{false, true} {
				profile := func(id string, coordination bool) ToolProfile {
					p := ToolProfile{ID: id, Records: []recordrelations.Kind{recordrelations.SessionKind}}
					if coordination {
						p.Records = append(p.Records, recordrelations.CoordinationKind)
					}
					return p
				}
				b := NewBoundary(Config{}, nil)
				live := callerThen
				b.SetProfileSource(func(_ context.Context, session string) []ToolProfile {
					if session != "parent" {
						return nil
					}
					return []ToolProfile{profile("caller", live), profile("worker", workerNow)}
				})
				ctx, err := b.WithToolProfileSnapshot(WithSessionID(t.Context(), "parent"), "caller")
				if err != nil {
					t.Fatal(err)
				}
				live = callerNow
				caller, knownCaller := b.CoordinationAllowed(ctx, "parent", "caller", false)
				worker, knownWorker := b.CoordinationAllowed(ctx, "parent", "worker", true)
				if !knownCaller || !knownWorker || caller != (callerThen && callerNow) || worker != workerNow {
					t.Errorf("caller %v to %v, worker %v: got caller %v/%v worker %v/%v", callerThen, callerNow, workerNow, caller, knownCaller, worker, knownWorker)
				}
				if _, known := b.CoordinationAllowed(ctx, "other", "caller", false); known {
					t.Error("invocation authorized another session")
				}
			}
		}
	}
}
