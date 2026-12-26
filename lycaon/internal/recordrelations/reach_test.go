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
	if err := nilAsk.CheckAsk(context.Background(), recordrelations.ReviewKind, recordrelations.ReviewRuns); err == nil {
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
			return errors.New("denied")
		},
	}
	if err := deniedAsk.CheckAsk(context.Background(), recordrelations.ReviewKind, recordrelations.ReviewRuns); err == nil {
		t.Fatal("CheckAsk with denying AdmitAsk must fail closed")
	}
	if err := deniedAsk.CheckAsk(context.Background(), recordrelations.CoordinationKind, recordrelations.Workers); err == nil {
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
	if err := approvedAsk.CheckAsk(context.Background(), recordrelations.SessionKind, recordrelations.Observations); err != nil || len(seenKinds) != 0 {
		t.Fatalf("ordinary non-ask read prompted: err=%v calls=%v", err, seenKinds)
	}
	if err := approvedAsk.CheckAsk(context.Background(), recordrelations.ReviewKind, recordrelations.ReviewRuns); err != nil {
		t.Fatalf("first approved CheckAsk failed: %v", err)
	}
	if err := approvedAsk.CheckAsk(context.Background(), recordrelations.ReviewKind, recordrelations.ReviewRuns); err != nil {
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

func TestCoordinatingWorkerReachFilterRows(t *testing.T) {
	workersMeta, _ := recordrelations.Lookup(string(recordrelations.Workers))
	makeWorkerRow := func(wid string) []any {
		row := make([]any, len(workersMeta.Columns))
		row[slices.Index(workersMeta.Columns, "worker_id")] = wid
		return row
	}
	workerRows := [][]any{
		makeWorkerRow("w-a"),
		makeWorkerRow("w-b"),
		makeWorkerRow("w-v1"),
		makeWorkerRow("w-v2"),
	}

	obsMeta, _ := recordrelations.Lookup(string(recordrelations.Observations))
	makeObs := func(h, sid, wid string) []any {
		row := make([]any, len(obsMeta.Columns))
		row[slices.Index(obsMeta.Columns, "handle_id")] = h
		row[slices.Index(obsMeta.Columns, "session_id")] = sid
		row[slices.Index(obsMeta.Columns, "worker_id")] = wid
		return row
	}
	obsRows := [][]any{
		makeObs("h-root", "sess-root", ""),
		makeObs("h-a-sess", "sess-a", ""),
		makeObs("h-a", "sess-a", "w-a"),
		makeObs("h-v1-sess", "sess-v1", ""),
		makeObs("h-v1", "sess-v1", "w-v1"),
		makeObs("h-b", "sess-b", "w-b"),
		makeObs("h-v2", "sess-v2", "w-v2"),
	}

	middle := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-a",
			IsWorker:            true,
			WorkerID:            "w-a",
			ChildWorkerSessions: map[string]string{"w-v1": "sess-v1"},
		},
	}
	gotWorkers := middle.FilterRows(recordrelations.Workers, workerRows, "")
	if len(gotWorkers) != 2 || gotWorkers[0][0] != "w-a" || gotWorkers[1][0] != "w-v1" {
		t.Fatalf("middle worker rows = %v, want [w-a w-v1]", gotWorkers)
	}
	gotObs := middle.FilterRows(recordrelations.Observations, obsRows, "")
	if len(gotObs) != 4 || gotObs[0][0] != "h-a-sess" || gotObs[1][0] != "h-a" || gotObs[2][0] != "h-v1-sess" || gotObs[3][0] != "h-v1" {
		t.Fatalf("middle observation rows = %v, want [h-a-sess h-a h-v1-sess h-v1]", gotObs)
	}

	leaf := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "sess-v1",
			IsWorker:  true,
			WorkerID:  "w-v1",
		},
	}
	gotLeafWorkers := leaf.FilterRows(recordrelations.Workers, workerRows, "")
	if len(gotLeafWorkers) != 1 || gotLeafWorkers[0][0] != "w-v1" {
		t.Fatalf("leaf worker rows = %v, want [w-v1]", gotLeafWorkers)
	}
	gotLeafObs := leaf.FilterRows(recordrelations.Observations, obsRows, "")
	if len(gotLeafObs) != 2 || gotLeafObs[0][0] != "h-v1-sess" || gotLeafObs[1][0] != "h-v1" {
		t.Fatalf("leaf observation rows = %v, want [h-v1-sess h-v1]", gotLeafObs)
	}
}
