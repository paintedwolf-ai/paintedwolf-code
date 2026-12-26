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

	// Boundary.RecordsReach must deny sandbox (except endpoint_readiness via loopback_probe),
	// deny command_results, allow scans on root DB, and deny definitions on root DB.
	b := NewBoundary(Config{}, profiles)
	reach, ok := b.RecordsReach(context.Background(), "s1", "web_research", nil, nil, recordrelations.Topology{IsWorker: true})
	if !ok {
		t.Fatal("RecordsReach returned !ok for web_research")
	}
	if reach.AllowedKind(recordrelations.SandboxKind) {
		t.Fatal("web_research must not allow sandbox kind")
	}
	if allowed, _ := reach.CanReadObject("endpoint_readiness", false); !allowed {
		t.Fatal("web_research must allow endpoint_readiness via loopback_probe")
	}
	// The probe stands in for a kind the profile leaves out, never for one a
	// rule denies or asks about.
	for effect, rule := range map[string]struct{ denied, asked map[recordrelations.Kind]bool }{
		"deny": {denied: map[recordrelations.Kind]bool{recordrelations.SandboxKind: true}},
		"ask":  {asked: map[recordrelations.Kind]bool{recordrelations.SandboxKind: true}},
	} {
		ruled, ok := b.RecordsReach(context.Background(), "s1", "web_research", rule.denied, rule.asked, recordrelations.Topology{IsWorker: true})
		if !ok {
			t.Fatalf("%s: no reach", effect)
		}
		allowed, _ := ruled.CanReadObject("endpoint_readiness", false)
		ask := ruled.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.SandboxKind}, []recordrelations.Name{recordrelations.EndpointReadiness})
		if allowed != (effect == "ask") || (ask != nil) != (effect == "ask") {
			t.Errorf("%s: allowed %t, approval %v", effect, allowed, ask)
		}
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

func TestBundledProfilesCoordinationRecordsEligibility(t *testing.T) {
	profiles, err := LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	if len(profiles) == 0 {
		t.Fatal("no bundled tool profiles loaded")
	}
	for _, p := range profiles {
		dispatches := p.ToolAllowed("task") || p.ToolAllowed("instruct_worker")
		workerRole := p.ToolAllowed("complete_leg") || p.ToolAllowed("message_coordinator")
		if (dispatches || workerRole) && !p.AllowsRecordKind(recordrelations.CoordinationKind) {
			t.Errorf("bundled profile %q participates in coordination (dispatches=%t worker=%t) but omits coordination from records: %v",
				p.ID, dispatches, workerRole, p.Records)
		}
	}

	// Boundary.RecordsReach preserves coordination read without approval for actors
	// in a coordination topology even when a deny or ask rule targets coordination.
	b := NewBoundary(Config{}, profiles)
	denied := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	asked := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}

	solo, ok := b.RecordsReach(context.Background(), "s-solo", "coordinator", denied, nil, recordrelations.Topology{SessionID: "s-solo"})
	if !ok {
		t.Fatal("RecordsReach failed for coordinator")
	}
	if solo.AllowedKind(recordrelations.CoordinationKind) {
		t.Fatal("coordinator without workers must respect coordination deny rule")
	}

	activeCoord, ok := b.RecordsReach(context.Background(), "s-coord", "coordinator", nil, asked, recordrelations.Topology{
		SessionID:           "s-coord",
		ChildWorkerSessions: map[string]string{"w-1": "s-w1"},
	})
	if !ok {
		t.Fatal("RecordsReach failed for active coordinator")
	}
	if !activeCoord.AllowedKind(recordrelations.CoordinationKind) || activeCoord.NeedsApproval(recordrelations.CoordinationKind) {
		t.Fatal("coordinator with workers must keep coordination read without approval")
	}
	if !activeCoord.AskKinds[recordrelations.CoordinationKind] {
		t.Fatal("ProfileReach dropped AskKinds[coordination] inside open coordination topology")
	}
	workersRel, ok := recordrelations.Lookup(string(recordrelations.Workers))
	if !ok || workersRel.Write == nil {
		t.Fatal("workers relation missing write spec")
	}
	for _, op := range workersRel.Write.Operations {
		got := activeCoord.NeedsWriteApproval(workersRel, op)
		if got != op.OpensNewRound {
			t.Errorf("NeedsWriteApproval(workers, %s) = %v, want %v (OpensNewRound)", op.ID, got, op.OpensNewRound)
		}
	}

	activeWorker, ok := b.RecordsReach(context.Background(), "s-w1", "web_research", denied, asked, recordrelations.Topology{
		SessionID: "s-w1",
		WorkerID:  "w-1",
		IsWorker:  true,
	})
	if !ok {
		t.Fatal("RecordsReach failed for active worker")
	}
	if !activeWorker.AllowedKind(recordrelations.CoordinationKind) || activeWorker.NeedsApproval(recordrelations.CoordinationKind) {
		t.Fatal("worker must keep coordination read without approval")
	}
}
