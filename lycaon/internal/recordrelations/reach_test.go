package recordrelations_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestExecutionCapabilityMarksInCatalog(t *testing.T) {
	cat, err := recordrelations.Load()
	if err != nil {
		t.Fatalf("load catalog: %v", err)
	}
	cmdRes, ok := cat.Relations[recordrelations.Name("command_results")]
	if !ok || cmdRes.ExecutionCapability != recordrelations.ExecutionCommand {
		t.Fatalf("command_results execution_capability = %q (ok=%t), want %q", cmdRes.ExecutionCapability, ok, recordrelations.ExecutionCommand)
	}
	ep, ok := cat.Relations[recordrelations.Name("endpoint_readiness")]
	if !ok || ep.ExecutionCapability != recordrelations.ExecutionLoopbackProbe {
		t.Fatalf("endpoint_readiness execution_capability = %q (ok=%t), want %q", ep.ExecutionCapability, ok, recordrelations.ExecutionLoopbackProbe)
	}
	// Unknown execution_capability must be rejected.
	bad := []byte("relations:\n  x:\n    database: records\n    kind: session\n    owner: processes\n    execution_capability: bogus\n    evidence: { kind: none }\n    untrusted: []\n    persistable: false\n    completeness: delivery_only\n    reader: none\n")
	if _, err := recordrelations.Parse(bad); err == nil {
		t.Fatal("Parse accepted unknown execution_capability")
	}
}

// A reader may read a relation exactly when a row of its own could reach it.
func TestReadableRelationsCanHaveRows(t *testing.T) {
	own := map[string]any{"session_id": "s-1", "worker_id": "w-1", "leg_id": "l-1", "root_id": "root-1", "assignment_id": "a-1"}
	coordinator := recordrelations.Topology{SessionID: "s-1", ChildWorkerSessions: map[string]string{"w-1": "s-1"}}
	worker := recordrelations.Topology{SessionID: "s-1", WorkerID: "w-1", LegID: "l-1", IsWorker: true}
	reviewer := worker
	reviewer.ReviewAssignments = map[string]bool{"a-1": true}
	readable := map[string]map[recordrelations.Name]bool{}
	for name, topology := range map[string]recordrelations.Topology{"coordinator": coordinator, "worker": worker, "reviewer": reviewer} {
		reach := recordrelations.Reach{Kinds: recordrelations.AllKinds(), CommandExecution: true, LoopbackProbe: true, Topology: topology}
		readable[name] = map[recordrelations.Name]bool{}
		for _, rel := range recordrelations.All() {
			row := make([]any, len(rel.Columns))
			for i, column := range rel.Columns {
				row[i] = own[column]
			}
			allowed, refusal := reach.CanReadObject(string(rel.Name), rel.Database == recordrelations.RootDatabase)
			if has := len(reach.FilterReadRows(rel.Name, []recordrelations.ReadRow{{Values: row}}, "")) == 1; allowed != has {
				t.Errorf("%s: %s readable=%t, its own row arrives=%t", name, rel.Name, allowed, has)
			}
			if !allowed && (refusal.Reason == "" || refusal.Reader != "coordinator") {
				t.Errorf("%s: %s refused as %+v, want a reason and the reader that has the rows", name, rel.Name, refusal)
			}
			readable[name][rel.Name] = allowed
		}
	}
	gained := 0
	for _, rel := range recordrelations.All() {
		if !readable["coordinator"][rel.Name] {
			t.Errorf("the coordinator cannot read %s", rel.Name)
		}
		if readable["worker"][rel.Name] == readable["reviewer"][rel.Name] {
			continue
		}
		gained++
		if rel.Kind != recordrelations.ReviewKind || readable["worker"][rel.Name] {
			t.Errorf("a review assignment changes %s to readable=%t", rel.Name, readable["reviewer"][rel.Name])
		}
	}
	if gained == 0 {
		t.Error("a review assignment opens no relation")
	}
}

func TestReachRulesAndWidening(t *testing.T) {
	if !recordrelations.ValidCommandScope(recordrelations.CommandScopeUnscoped) || !recordrelations.ValidCommandScope(recordrelations.CommandScopeRecords) || recordrelations.ValidCommandScope("bogus") {
		t.Fatal("ValidCommandScope mismatch")
	}
	if _, ok := recordrelations.ParseKind("sixth_kind"); ok {
		t.Fatal("ParseKind accepted unknown kind")
	}

	worker := recordrelations.Reach{
		Kinds: map[recordrelations.Kind]bool{
			recordrelations.SessionKind:      true,
			recordrelations.RootKind:         true,
			recordrelations.CoordinationKind: true,
			recordrelations.ReviewKind:       true,
		},
		CommandScope:     recordrelations.CommandScopeRecords,
		RootRelations:    []string{"scans"},
		CommandExecution: false,
		LoopbackProbe:    true,
		Topology: recordrelations.Topology{
			SessionID:         "sess-w1",
			LegID:             "leg-1",
			WorkerID:          "worker-1",
			IsWorker:          true,
			VisibleRoots:      map[string]bool{"root-a": true},
			ReviewAssignments: map[string]bool{"assign-1": true},
		},
	}

	// Requested widening: a worker is refused and a root session granted, for
	// the listed results and for their lines alike.
	rootSess := worker
	rootSess.Topology.IsWorker = false
	for _, rel := range []recordrelations.Name{recordrelations.Observations, recordrelations.ObservationLines} {
		for _, own := range []string{"", "session"} {
			if err := worker.CheckWidening(rel, own); err != nil {
				t.Fatalf("%s scope %q refused: %v", rel, own, err)
			}
		}
		for _, wide := range []string{"subtree", "project", "all"} {
			err := worker.CheckWidening(rel, wide)
			if err == nil || err.Scope != wide || err.Reader != "coordinator" || err.Kind != recordrelations.SessionKind {
				t.Fatalf("worker widening %s to %q = %+v, want refused", rel, wide, err)
			}
			if err := rootSess.CheckWidening(rel, wide); err != nil {
				t.Fatalf("root session widening %s to %q refused: %v", rel, wide, err)
			}
		}
		if err := rootSess.CheckWidening(rel, "bogus"); err == nil {
			t.Fatalf("unknown scope of %s accepted", rel)
		}
	}

	// Topology row filtering on observations: worker sees only own leg, root sees subtree or widened.
	obsMeta, ok := recordrelations.Lookup(string(recordrelations.Observations))
	if !ok {
		t.Fatal("observations missing from compiled catalog")
	}
	makeObs := func(handle, sid, wid, leg, rid string) recordrelations.ReadRow {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = handle
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		row[slices.Index(obsMeta.Columns, "root_id")] = rid
		return recordrelations.ReadRow{Values: row}
	}
	rows := []recordrelations.ReadRow{
		makeObs("h1", "sess-w1", "worker-1", "leg-1", "root-a"),
		makeObs("h2", "sess-w2", "worker-2", "leg-2", "root-a"),
		makeObs("h3", "sess-w1", "worker-1", "leg-1", "root-hidden"),
	}
	gotWorker := worker.FilterReadRows(recordrelations.Observations, rows, "")
	if len(gotWorker) != 1 || gotWorker[0].Values[0] != "h1" {
		t.Fatalf("worker filtered observations = %v, want only h1", gotWorker)
	}
	gotWide := rootSess.FilterReadRows(recordrelations.Observations, rows, "project")
	if len(gotWide) != 2 || gotWide[0].Values[0] != "h1" || gotWide[1].Values[0] != "h2" {
		t.Fatalf("root widened observations = %v, want h1 and h2 (root-hidden excluded)", gotWide)
	}
}

func TestStrictTopologyFailClosedAndAsk(t *testing.T) {
	obsMeta, ok := recordrelations.Lookup(string(recordrelations.Observations))
	if !ok {
		t.Fatal("observations missing")
	}
	makeObs := func(handle, sid, wid, leg string) recordrelations.ReadRow {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = handle
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		return recordrelations.ReadRow{Values: row}
	}
	rows := []recordrelations.ReadRow{
		makeObs("h-root", "sess-root", "", ""),
		makeObs("h-child", "sess-child", "w-child", "leg-child"),
		makeObs("h-unrelated", "sess-other", "w-other", "leg-other"),
	}

	// Empty-ID worker fails closed (never skips comparisons).
	emptyWorker := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{IsWorker: true}}
	if got := emptyWorker.FilterReadRows(recordrelations.Observations, rows, ""); len(got) != 0 {
		t.Fatalf("empty-ID worker admitted %d rows, want 0", len(got))
	}

	// Root session sees only its own session and declared child lineage, never
	// Root session sees its own session and paired child worker/session rows, never
	// an unrelated session merely because worker_id is nonempty, never swapped
	// sibling pairs within the visible subtree, and never a foreign session paired
	// with a known child worker or a foreign worker on an owned session.
	rows = append(rows,
		makeObs("h-child-b", "sess-child-b", "w-child-b", "leg-child-b"),
		makeObs("h-swapped-sibling", "sess-child", "w-child-b", "leg-child"),
		makeObs("h-foreign-sess-known-worker", "sess-foreign", "w-child", "leg-child"),
		makeObs("h-own-sess-foreign-worker", "sess-child", "w-foreign", "leg-child"),
	)
	root := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "sess-root",
			ChildWorkerSessions: map[string]string{
				"w-child":   "sess-child",
				"w-child-b": "sess-child-b",
			},
		},
	}
	gotRoot := root.FilterReadRows(recordrelations.Observations, rows, "")
	if len(gotRoot) != 3 || gotRoot[0].Values[0] != "h-root" || gotRoot[1].Values[0] != "h-child" || gotRoot[2].Values[0] != "h-child-b" {
		t.Fatalf("root filtered = %v, want [h-root h-child h-child-b] (swapped siblings and mismatched pairs must be excluded)", gotRoot)
	}
	// Explicit root observations widening preserves all rows.
	if widened := root.FilterReadRows(recordrelations.Observations, rows, "project"); len(widened) != len(rows) {
		t.Fatalf("root widened filtered = %d rows, want %d", len(widened), len(rows))
	}
	// Shared findings remain visible whichever worker wrote them.
	sfMeta, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
	sfRow := make([]any, len(sfMeta.Columns))
	sfRow[slices.Index(sfMeta.Columns, "finding_id")] = "f-1"
	sfRow[slices.Index(sfMeta.Columns, "agent")] = "w-other"
	if gotSF := root.FilterReadRows(recordrelations.SharedFindings, []recordrelations.ReadRow{{Values: sfRow}}, ""); len(gotSF) != 1 {
		t.Fatalf("shared_findings filtered = %d, want 1", len(gotSF))
	}

	// Ask rule enforces strict one-decision-per-call semantics:
	// 1. Nil AdmitAsk fails closed.
	nilAsk := recordrelations.Reach{
		Kinds:    recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{recordrelations.ReviewKind: true},
	}
	if err := nilAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err == nil {
		t.Fatal("CheckAsk with nil AdmitAsk must fail closed")
	}
	// 2. Denied first decision locks the call: subsequent unreviewed ask kind refuses without re-prompting.
	var deniedCalls int
	deniedAsk := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:       true,
			recordrelations.CoordinationKind: true,
		},
		AdmitAsk: func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
			deniedCalls++
			return recordrelations.ErrAskDenied
		},
	}
	if err := deniedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err == nil {
		t.Fatal("CheckAsk with denying AdmitAsk must fail closed")
	}
	if err := deniedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.CoordinationKind}, []recordrelations.Name{recordrelations.Workers}); err == nil {
		t.Fatal("second CheckAsk after denial must refuse without re-prompting")
	}
	if deniedCalls != 1 {
		t.Fatalf("denied ask calls = %d, want 1 (no re-prompt after denial)", deniedCalls)
	}
	// 3. Approved first decision covers only the reviewed kinds for this call;
	// ordinary non-ask kinds never prompt, repeating an approved kind never re-prompts,
	// and a subsequent unreviewed ask kind refuses without re-prompting.
	var seenKinds [][]recordrelations.Kind
	approvedAsk := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, _ []recordrelations.Name) error {
			seenKinds = append(seenKinds, slices.Clone(kinds))
			return nil
		},
	}
	if err := approvedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.SessionKind}, []recordrelations.Name{recordrelations.Observations}); err != nil || len(seenKinds) != 0 {
		t.Fatalf("ordinary non-ask read prompted: err=%v calls=%v", err, seenKinds)
	}
	if err := approvedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err != nil {
		t.Fatalf("first approved CheckAsk failed: %v", err)
	}
	if err := approvedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err != nil {
		t.Fatalf("repeat approved CheckAsk failed: %v", err)
	}
	if len(seenKinds) != 1 || !slices.Equal(seenKinds[0], []recordrelations.Kind{recordrelations.ReviewKind}) {
		t.Fatalf("review ask calls = %v, want single [review]", seenKinds)
	}
	if err := approvedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}, []recordrelations.Name{recordrelations.ReviewRuns, recordrelations.Processes}); err == nil {
		t.Fatal("subsequent unreviewed ask kind after first decision must be refused without re-prompting")
	}
	if len(seenKinds) != 1 {
		t.Fatalf("ask calls after unreviewed follow-up = %v, want still 1", seenKinds)
	}
}
