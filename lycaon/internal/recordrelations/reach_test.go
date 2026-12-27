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
	gotWorker, covWorker := worker.FilterReadRows(recordrelations.Observations, rows, "")
	if len(gotWorker) != 1 || gotWorker[0].Values[0] != "h1" {
		t.Fatalf("worker filtered observations = %v, want only h1", gotWorker)
	}
	if len(covWorker) != 0 {
		t.Fatalf("delivery_only observations coverage = %+v, want empty", covWorker)
	}
	gotWide, covWide := rootSess.FilterReadRows(recordrelations.Observations, rows, "project")
	if len(gotWide) != 2 || gotWide[0].Values[0] != "h1" || gotWide[1].Values[0] != "h2" {
		t.Fatalf("root widened observations = %v, want h1 and h2 (root-hidden excluded)", gotWide)
	}
	if len(covWide) != 0 {
		t.Fatalf("delivery_only observations widened coverage = %+v, want empty", covWide)
	}
	// On a retained_body relation (workers), dropping another worker's row reports withheld with constant count 1.
	wMeta, ok := recordrelations.Lookup(string(recordrelations.Workers))
	if !ok {
		t.Fatal("workers missing")
	}
	makeWorkerRow := func(wid string) recordrelations.ReadRow {
		row := make([]any, len(wMeta.Columns))
		row[slices.Index(wMeta.Columns, "worker_id")] = wid
		return recordrelations.ReadRow{Values: row}
	}
	wRows := []recordrelations.ReadRow{makeWorkerRow("worker-1"), makeWorkerRow("worker-2"), makeWorkerRow("worker-3")}
	gotWorkers, covWorkers := worker.FilterReadRows(recordrelations.Workers, wRows, "")
	if len(gotWorkers) != 1 || gotWorkers[0].Values[0] != "worker-1" {
		t.Fatalf("worker filtered workers = %v, want only worker-1", gotWorkers)
	}
	if len(covWorkers) != 1 || covWorkers[0].Reason != recordrelations.ReasonWithheld || covWorkers[0].Count != 1 || covWorkers[0].Relation != recordrelations.Workers {
		t.Fatalf("workers dropped-row coverage = %+v, want single withheld entry with count 1", covWorkers)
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
	if got, cov := emptyWorker.FilterReadRows(recordrelations.Observations, rows, ""); len(got) != 0 || len(cov) != 0 {
		t.Fatalf("empty-ID worker admitted %d observations rows (cov=%+v), want 0 with no coverage on delivery_only", len(got), cov)
	}
	// Relation-level withholding reports withheld even with zero rows and never leaks existence.
	for _, rel := range []recordrelations.Name{recordrelations.Workflows, recordrelations.Workers, recordrelations.WorkerPaths, recordrelations.OverlayPaths, recordrelations.ReviewSubjects} {
		_, cov := emptyWorker.FilterReadRows(rel, nil, "")
		if len(cov) != 1 || cov[0].Reason != recordrelations.ReasonWithheld || cov[0].Count != 1 || cov[0].Relation != rel {
			t.Fatalf("empty-ID worker on %s with 0 rows: cov=%+v, want single withheld entry", rel, cov)
		}
	}
	// delivery_only relations stay without withheld coverage even when rows are dropped.
	rrMeta, _ := recordrelations.Lookup(string(recordrelations.ReviewRuns))
	rrRow := make([]any, len(rrMeta.Columns))
	if got, cov := emptyWorker.FilterReadRows(recordrelations.ReviewRuns, []recordrelations.ReadRow{{Values: rrRow}}, ""); len(got) != 0 || len(cov) != 0 {
		t.Fatalf("delivery_only review_runs filtered = %d rows, cov=%+v, want 0 rows and no coverage", len(got), cov)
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
	gotRoot, _ := root.FilterReadRows(recordrelations.Observations, rows, "")
	if len(gotRoot) != 3 || gotRoot[0].Values[0] != "h-root" || gotRoot[1].Values[0] != "h-child" || gotRoot[2].Values[0] != "h-child-b" {
		t.Fatalf("root filtered = %v, want [h-root h-child h-child-b] (swapped siblings and mismatched pairs must be excluded)", gotRoot)
	}
	// Explicit root observations widening preserves all rows.
	if widened, cov := root.FilterReadRows(recordrelations.Observations, rows, "project"); len(widened) != len(rows) || len(cov) != 0 {
		t.Fatalf("root widened filtered = %d rows (cov=%+v), want %d with no coverage", len(widened), cov, len(rows))
	}
	// Shared findings remain visible whichever worker wrote them.
	sfMeta, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
	sfRow := make([]any, len(sfMeta.Columns))
	sfRow[slices.Index(sfMeta.Columns, "finding_id")] = "f-1"
	sfRow[slices.Index(sfMeta.Columns, "agent")] = "w-other"
	if gotSF, cov := root.FilterReadRows(recordrelations.SharedFindings, []recordrelations.ReadRow{{Values: sfRow}}, ""); len(gotSF) != 1 || len(cov) != 0 {
		t.Fatalf("shared_findings filtered = %d (cov=%+v), want 1 with no coverage", len(gotSF), cov)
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

type withheldRoleFixture struct {
	name          string
	reach         recordrelations.Reach
	ownRow        func(recordrelations.Relation) recordrelations.ReadRow
	wholeWithheld map[recordrelations.Name]bool
}

func makeReachRow(meta recordrelations.Relation, sid, wid, leg, root, assign, sb string) recordrelations.ReadRow {
	vals := make([]any, len(meta.Columns))
	set := func(col, v string) {
		if idx := slices.Index(meta.Columns, col); idx >= 0 {
			vals[idx] = v
		}
	}
	set("session_id", sid)
	set("worker_id", wid)
	set("leg_id", leg)
	set("root_id", root)
	set("assignment_id", assign)
	set("sandbox_id", sb)
	return recordrelations.ReadRow{Values: vals}
}

func withheldRoleFixtures() []withheldRoleFixture {
	coordinator := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:           "sess-coord",
			RootSessionID:       "sess-coord",
			SandboxID:           "sb-coord",
			VisibleRoots:        map[string]bool{"root-vis": true},
			ChildWorkerSessions: map[string]string{"w-1": "sess-w1"},
		},
	}
	worker := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-coord",
			WorkerID:      "w-1",
			WorkerJobID:   "job-1",
			LegID:         "leg-1",
			SandboxID:     "sb-w1",
			IsWorker:      true,
			VisibleRoots:  map[string]bool{"root-vis": true},
		},
	}
	workerMissingID := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:     "sess-w1",
			RootSessionID: "sess-coord",
			WorkerJobID:   "job-1",
			IsWorker:      true,
			VisibleRoots:  map[string]bool{"root-vis": true},
		},
	}
	reviewer := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID:         "sess-rev",
			RootSessionID:     "sess-coord",
			WorkerID:          "w-rev",
			WorkerJobID:       "job-rev",
			ActiveRunID:       "run-1",
			LegID:             "leg-rev",
			SandboxID:         "sb-rev",
			IsWorker:          true,
			VisibleRoots:      map[string]bool{"root-vis": true},
			ReviewAssignments: map[string]bool{"assign-1": true},
		},
	}
	reviewerMissingRun := reviewer
	reviewerMissingRun.Topology.ActiveRunID = ""
	reviewerMissingJob := reviewer
	reviewerMissingJob.Topology.WorkerJobID = ""

	return []withheldRoleFixture{
		{
			name:          "coordinator",
			reach:         coordinator,
			ownRow:        func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-coord", "", "", "root-vis", "assign-1", "sb-coord") },
			wholeWithheld: map[recordrelations.Name]bool{},
		},
		{
			name:          "worker",
			reach:         worker,
			ownRow:        func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-w1", "w-1", "leg-1", "root-vis", "assign-1", "sb-w1") },
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true, recordrelations.ReviewSubjects: true},
		},
		{
			name:   "worker_missing_id",
			reach:  workerMissingID,
			ownRow: func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-w1", "w-1", "leg-1", "root-vis", "assign-1", "sb-w1") },
			wholeWithheld: map[recordrelations.Name]bool{
				recordrelations.Workflows:      true,
				recordrelations.Workers:        true,
				recordrelations.WorkerPaths:    true,
				recordrelations.OverlayPaths:   true,
				recordrelations.ReviewSubjects: true,
			},
		},
		{
			name:          "reviewer",
			reach:         reviewer,
			ownRow:        func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-rev", "w-rev", "leg-rev", "root-vis", "assign-1", "sb-rev") },
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true},
		},
		{
			name:          "reviewer_missing_active_run",
			reach:         reviewerMissingRun,
			ownRow:        func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-rev", "w-rev", "leg-rev", "root-vis", "assign-1", "sb-rev") },
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true, recordrelations.ReviewSubjects: true},
		},
		{
			name:          "reviewer_missing_job_id",
			reach:         reviewerMissingJob,
			ownRow:        func(m recordrelations.Relation) recordrelations.ReadRow { return makeReachRow(m, "sess-rev", "w-rev", "leg-rev", "root-vis", "assign-1", "sb-rev") },
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true, recordrelations.ReviewSubjects: true},
		},
	}
}

// TestFilterReadRowsWithheldEveryRelationByRole checks every catalog relation
// for coordinator, worker, incomplete-identity worker, and reviewer roles,
// asserting exact single withheld coverage (count 1) wherever Reach limits the
// relation or drops rows on a relation whose completeness allows withheld, and
// zero coverage on delivery_only relations or unlimited reads.
func TestFilterReadRowsWithheldEveryRelationByRole(t *testing.T) {
	checkSingleWithheld := func(t *testing.T, label string, rel recordrelations.Name, cov []recordrelations.CoverageEntry, want bool) {
		t.Helper()
		if !want {
			if len(cov) != 0 {
				t.Errorf("%s: got coverage %+v, want none", label, cov)
			}
			return
		}
		if len(cov) != 1 || cov[0].Relation != rel || cov[0].Reason != recordrelations.ReasonWithheld || cov[0].Count != 1 {
			t.Errorf("%s: got coverage %+v, want single withheld entry with count 1", label, cov)
		}
	}

	for _, role := range withheldRoleFixtures() {
		for _, meta := range recordrelations.All() {
			allowsWithheld := meta.Completeness.Allows(recordrelations.ReasonWithheld)
			whole := role.wholeWithheld[meta.Name]

			// Empty input: only whole-relation withholding emits withheld (when allowed).
			gotEmpty, covEmpty := role.reach.FilterReadRows(meta.Name, nil, "")
			if len(gotEmpty) != 0 {
				t.Errorf("%s/%s empty: got %d rows, want 0", role.name, meta.Name, len(gotEmpty))
			}
			checkSingleWithheld(t, role.name+"/"+string(meta.Name)+"/empty", meta.Name, covEmpty, whole && allowsWithheld)

			// Own + foreign row: withheld iff whole-relation withheld OR a row was dropped, and allowed by completeness.
			foreign := makeReachRow(meta, "sess-foreign", "w-foreign", "leg-foreign", "root-hidden", "assign-foreign", "sb-foreign")
			input := []recordrelations.ReadRow{role.ownRow(meta), foreign}
			got, cov := role.reach.FilterReadRows(meta.Name, input, "")
			if whole && len(got) != 0 {
				t.Errorf("%s/%s whole-withheld: got %d rows, want 0", role.name, meta.Name, len(got))
			}
			wantWithheld := allowsWithheld && (whole || len(got) < len(input))
			checkSingleWithheld(t, role.name+"/"+string(meta.Name)+"/mixed", meta.Name, cov, wantWithheld)
		}
	}
}
