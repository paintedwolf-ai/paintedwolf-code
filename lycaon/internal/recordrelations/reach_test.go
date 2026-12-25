package recordrelations_test

import (
	"context"
	"errors"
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

	// Observations scope widening: worker refused, root session granted.
	if err := worker.CheckWidening(recordrelations.Observations, ""); err != nil {
		t.Fatalf("empty scope refused: %v", err)
	}
	if err := worker.CheckWidening(recordrelations.Observations, "session"); err != nil {
		t.Fatalf("session scope refused: %v", err)
	}
	for _, wide := range []string{"project", "all"} {
		err := worker.CheckWidening(recordrelations.Observations, wide)
		if err == nil || err.Scope != wide || err.Reader != "coordinator" || err.Kind != recordrelations.SessionKind {
			t.Fatalf("worker widening %q = %+v, want refused", wide, err)
		}
	}
	rootSess := worker
	rootSess.Topology.IsWorker = false
	for _, wide := range []string{"project", "all"} {
		if err := rootSess.CheckWidening(recordrelations.Observations, wide); err != nil {
			t.Fatalf("root session widening %q refused: %v", wide, err)
		}
	}
	if err := rootSess.CheckWidening(recordrelations.Observations, "bogus"); err == nil {
		t.Fatal("unknown scope accepted")
	}

	// Topology row filtering on observations: worker sees only own leg, root sees subtree or widened.
	obsMeta, ok := recordrelations.Lookup(string(recordrelations.Observations))
	if !ok {
		t.Fatal("observations missing from compiled catalog")
	}
	makeObs := func(handle, sid, wid, leg, rid string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = handle
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		row[slices.Index(obsMeta.Columns, "root_id")] = rid
		return row
	}
	rows := [][]any{
		makeObs("h1", "sess-w1", "worker-1", "leg-1", "root-a"),
		makeObs("h2", "sess-w2", "worker-2", "leg-2", "root-a"),
		makeObs("h3", "sess-w1", "worker-1", "leg-1", "root-hidden"),
	}
	gotWorker := worker.FilterRows(recordrelations.Observations, rows, "")
	if len(gotWorker) != 1 || gotWorker[0][0] != "h1" {
		t.Fatalf("worker filtered observations = %v, want only h1", gotWorker)
	}
	gotWide := rootSess.FilterRows(recordrelations.Observations, rows, "project")
	if len(gotWide) != 2 || gotWide[0][0] != "h1" || gotWide[1][0] != "h2" {
		t.Fatalf("root widened observations = %v, want h1 and h2 (root-hidden excluded)", gotWide)
	}
}

func TestStrictTopologyFailClosedAndAsk(t *testing.T) {
	obsMeta, ok := recordrelations.Lookup(string(recordrelations.Observations))
	if !ok {
		t.Fatal("observations missing")
	}
	makeObs := func(handle, sid, wid, leg string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = handle
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		row[slices.Index(obsMeta.Columns, "leg_id")] = leg
		return row
	}
	rows := [][]any{
		makeObs("h-root", "sess-root", "", ""),
		makeObs("h-child", "sess-child", "w-child", "leg-child"),
		makeObs("h-unrelated", "sess-other", "w-other", "leg-other"),
	}

	// Empty-ID worker fails closed (never skips comparisons).
	emptyWorker := recordrelations.Reach{Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{IsWorker: true}}
	if got := emptyWorker.FilterRows(recordrelations.Observations, rows, ""); len(got) != 0 {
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
	gotRoot := root.FilterRows(recordrelations.Observations, rows, "")
	if len(gotRoot) != 3 || gotRoot[0][0] != "h-root" || gotRoot[1][0] != "h-child" || gotRoot[2][0] != "h-child-b" {
		t.Fatalf("root filtered = %v, want [h-root h-child h-child-b] (swapped siblings and mismatched pairs must be excluded)", gotRoot)
	}
	// Explicit root observations widening preserves all rows.
	if widened := root.FilterRows(recordrelations.Observations, rows, "project"); len(widened) != len(rows) {
		t.Fatalf("root widened filtered = %d rows, want %d", len(widened), len(rows))
	}
	// Shared findings remain visible whichever worker wrote them.
	sfMeta, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
	sfRow := make([]any, len(sfMeta.Columns))
	sfRow[slices.Index(sfMeta.Columns, "finding_id")] = "f-1"
	sfRow[slices.Index(sfMeta.Columns, "agent")] = "w-other"
	if gotSF := root.FilterRows(recordrelations.SharedFindings, [][]any{sfRow}, ""); len(gotSF) != 1 {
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

func TestOpenCoordinationReadsWithoutApproval(t *testing.T) {
	withheld := map[recordrelations.Kind]bool{recordrelations.SessionKind: true}
	askCoord := map[recordrelations.Kind]bool{recordrelations.CoordinationKind: true}
	var prompts int
	admit := func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
		prompts++
		return errors.New("must not prompt")
	}
	// Approval is asked for before a statement runs and required again while it reads.
	requireOpenCoordination := func(who string, reach *recordrelations.Reach, rel recordrelations.Name) {
		t.Helper()
		if err := reach.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.CoordinationKind}, []recordrelations.Name{rel}); err != nil {
			t.Fatalf("%s asking ahead for %s = %v, want nil", who, rel, err)
		}
		if err := reach.RequireApproval(recordrelations.CoordinationKind, rel, recordrelations.ApprovalRequired); err != nil {
			t.Fatalf("%s reading %s = %v, want nil", who, rel, err)
		}
	}

	// A coordinator whose workers have finished respects withheld coordination.
	solo := recordrelations.Reach{
		Kinds:    withheld,
		AskKinds: askCoord,
		AdmitAsk: admit,
		Topology: recordrelations.Topology{SessionID: "sess-solo", ChildWorkerSessions: map[string]string{"w-1": "sess-w1"}},
	}
	if !solo.NeedsApproval(recordrelations.CoordinationKind) {
		t.Fatal("finished coordination must require the approval its rule asks for")
	}
	if solo.AllowedKind(recordrelations.CoordinationKind) {
		t.Fatal("finished coordination with withheld coordination must not allow coordination")
	}
	if ok, _ := solo.CanReadObject("workers", false); ok {
		t.Fatal("finished coordination with withheld coordination must not read workers")
	}
	if err := solo.RequireApproval(recordrelations.CoordinationKind, recordrelations.Workers, recordrelations.ApprovalRequired); err == nil {
		t.Fatal("finished coordination must not read workers before anyone approved")
	}

	// A worker whose round runs always reads coordination with no approval.
	worker := recordrelations.Reach{
		Kinds:    withheld,
		AskKinds: askCoord,
		AdmitAsk: admit,
		Topology: recordrelations.Topology{SessionID: "sess-w1", WorkerID: "w-1", LegID: "leg-1", IsWorker: true, CoordinationOpen: true},
	}
	if !worker.AllowedKind(recordrelations.CoordinationKind) {
		t.Fatal("worker must always allow coordination kind")
	}
	if worker.NeedsApproval(recordrelations.CoordinationKind) {
		t.Fatal("worker must not require approval for coordination kind")
	}
	if ok, err := worker.CanReadObject("worker_rounds", false); !ok || err != nil {
		t.Fatalf("worker CanReadObject(worker_rounds) = (%t, %v), want (true, nil)", ok, err)
	}
	requireOpenCoordination("worker", &worker, recordrelations.WorkerRounds)

	// Coordinator with open workers always reads coordination with no approval.
	coord := recordrelations.Reach{
		Kinds:    withheld,
		AskKinds: askCoord,
		AdmitAsk: admit,
		Topology: recordrelations.Topology{
			SessionID:           "sess-coord",
			ChildWorkerSessions: map[string]string{"w-1": "sess-w1"},
			CoordinationOpen:    true,
		},
	}
	if !coord.AllowedKind(recordrelations.CoordinationKind) || coord.NeedsApproval(recordrelations.CoordinationKind) {
		t.Fatal("coordinator with workers must read coordination without approval")
	}
	if ok, err := coord.CanReadObject("workers", false); !ok || err != nil {
		t.Fatalf("coordinator CanReadObject(workers) = (%t, %v), want (true, nil)", ok, err)
	}
	requireOpenCoordination("coordinator", &coord, recordrelations.Workers)
	if prompts != 0 {
		t.Fatalf("open coordination triggered %d approval prompts, want 0", prompts)
	}
}

// Whatever kinds a relation's rows have, a person is asked about each one that
// needs approval, and only a relation whose every kind is denied is refused.
func TestEveryKindOfARelationIsAskedAboutAndDeniedByItself(t *testing.T) {
	for _, rel := range recordrelations.All() {
		kinds := rel.Kinds()
		full := func() recordrelations.Reach {
			return recordrelations.Reach{Kinds: recordrelations.AllKinds(), CommandExecution: true, LoopbackProbe: true}
		}
		asked := full()
		asked.AskKinds = recordrelations.AllKinds()
		if got := asked.KindsToApprove(rel); !slices.Equal(got, kinds) {
			t.Errorf("%s asks about %v, want %v", rel.Name, got, kinds)
		}
		denied := full()
		denied.DeniedKinds = map[recordrelations.Kind]bool{}
		for i, kind := range kinds {
			one := full()
			one.AskKinds = map[recordrelations.Kind]bool{kind: true}
			if got := one.KindsToApprove(rel); !slices.Equal(got, []recordrelations.Kind{kind}) || one.Readable(kind) {
				t.Errorf("%s with %s to approve asks about %v and reads it: %v", rel.Name, kind, got, one.Readable(kind))
			}
			denied.DeniedKinds[kind] = true
			if denied.Readable(kind) {
				t.Errorf("%s rows of denied kind %s are readable", rel.Name, kind)
			}
			if ok, _ := denied.CanReadObject(string(rel.Name), rel.Database == recordrelations.RootDatabase); ok != (i < len(kinds)-1) {
				t.Errorf("%s with %d of %d kinds denied is readable: %v", rel.Name, i+1, len(kinds), ok)
			}
		}
	}
}
