package recordrelations_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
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
	gotWorker, _ := worker.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, "")
	if len(gotWorker) != 1 || gotWorker[0].Values[0] != "h1" {
		t.Fatalf("worker filtered observations = %v, want only h1", gotWorker)
	}
	gotWide, _ := rootSess.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, "project")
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

func TestStrictTopologyFailClosed(t *testing.T) {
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
	if got, _ := emptyWorker.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, ""); len(got) != 0 {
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
	gotRoot, _ := root.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, "")
	if len(gotRoot) != 3 || gotRoot[0].Values[0] != "h-root" || gotRoot[1].Values[0] != "h-child" || gotRoot[2].Values[0] != "h-child-b" {
		t.Fatalf("root filtered = %v, want [h-root h-child h-child-b] (swapped siblings and mismatched pairs must be excluded)", gotRoot)
	}
	// Explicit root observations widening preserves all rows.
	if widened, _ := root.FilterReadRows(recordrelations.Observations, rows, recordrelations.Request{}, "project"); len(widened) != len(rows) {
		t.Fatalf("root widened filtered = %d rows, want %d", len(widened), len(rows))
	}
	// Shared findings remain visible whichever worker wrote them.
	sfMeta, _ := recordrelations.Lookup(string(recordrelations.SharedFindings))
	sfRow := make([]any, len(sfMeta.Columns))
	sfRow[slices.Index(sfMeta.Columns, "finding_id")] = "f-1"
	sfRow[slices.Index(sfMeta.Columns, "agent")] = "w-other"
	if gotSF, _ := root.FilterReadRows(recordrelations.SharedFindings, []recordrelations.ReadRow{{Values: sfRow}}, recordrelations.Request{}, ""); len(gotSF) != 1 {
		t.Fatalf("shared_findings filtered = %d, want 1", len(gotSF))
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
			LegID:             "leg-rev",
			SandboxID:         "sb-rev",
			IsWorker:          true,
			VisibleRoots:      map[string]bool{"root-vis": true},
			ReviewAssignments: map[string]bool{"assign-1": true},
		},
	}

	return []withheldRoleFixture{
		{
			name:  "coordinator",
			reach: coordinator,
			ownRow: func(m recordrelations.Relation) recordrelations.ReadRow {
				return makeReachRow(m, "sess-coord", "", "", "root-vis", "assign-1", "sb-coord")
			},
			wholeWithheld: map[recordrelations.Name]bool{},
		},
		{
			name:  "worker",
			reach: worker,
			ownRow: func(m recordrelations.Relation) recordrelations.ReadRow {
				return makeReachRow(m, "sess-w1", "w-1", "leg-1", "root-vis", "assign-1", "sb-w1")
			},
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true, recordrelations.ReviewSubjects: true},
		},
		{
			name:  "worker_missing_id",
			reach: workerMissingID,
			ownRow: func(m recordrelations.Relation) recordrelations.ReadRow {
				return makeReachRow(m, "sess-w1", "w-1", "leg-1", "root-vis", "assign-1", "sb-w1")
			},
			wholeWithheld: map[recordrelations.Name]bool{
				recordrelations.Workflows:      true,
				recordrelations.Workers:        true,
				recordrelations.WorkerPaths:    true,
				recordrelations.OverlayPaths:   true,
				recordrelations.ReviewSubjects: true,
			},
		},
		{
			name:  "reviewer",
			reach: reviewer,
			ownRow: func(m recordrelations.Relation) recordrelations.ReadRow {
				return makeReachRow(m, "sess-rev", "w-rev", "leg-rev", "root-vis", "assign-1", "sb-rev")
			},
			wholeWithheld: map[recordrelations.Name]bool{recordrelations.Workflows: true},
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

// TestFilterReadRowsWorkerNarrowedExactIDOnUnfilteredRows verifies that when
// Reach filters unfiltered rows of a worker-narrowed relation, withheld is true
// only when a dropped peer row actually matches the requested exact id (never
// for own-id, nonexistent-id, or non-id queries).
func TestFilterReadRowsWorkerNarrowedExactIDOnUnfilteredRows(t *testing.T) {
	meta, ok := recordrelations.Lookup(string(recordrelations.Workers))
	if !ok {
		t.Fatal("workers relation missing")
	}
	makeWorker := func(wid, taskID, childSess string) recordrelations.ReadRow {
		vals := make([]any, len(meta.Columns))
		vals[slices.Index(meta.Columns, "worker_id")] = wid
		vals[slices.Index(meta.Columns, "latest_task_id")] = taskID
		vals[slices.Index(meta.Columns, "child_session_id")] = childSess
		return recordrelations.ReadRow{Values: vals}
	}
	unfiltered := []recordrelations.ReadRow{
		makeWorker("w1", "task-w1", "chat-w1"),
		makeWorker("w2", "task-w2", "chat-w2"),
	}
	reach := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		Topology: recordrelations.Topology{
			SessionID: "chat-w1",
			WorkerID:  "w1",
			IsWorker:  true,
		},
	}
	cases := []struct {
		name         string
		req          recordrelations.Request
		wantWithheld bool
	}{
		{name: "no_id", req: recordrelations.Request{}, wantWithheld: false},
		{name: "own_id", req: recordrelations.Request{Equal: map[string]any{"worker_id": "w1"}}, wantWithheld: false},
		{name: "peer_id", req: recordrelations.Request{Equal: map[string]any{"worker_id": "w2"}}, wantWithheld: true},
		{name: "peer_task_id", req: recordrelations.Request{Equal: map[string]any{"latest_task_id": "task-w2"}}, wantWithheld: true},
		{name: "nonexistent_id", req: recordrelations.Request{Equal: map[string]any{"worker_id": "w-missing"}}, wantWithheld: false},
	}
	for _, tc := range cases {
		got, withheld := reach.FilterReadRows(recordrelations.Workers, unfiltered, tc.req, "")
		if len(got) != 1 || got[0].Values[slices.Index(meta.Columns, "worker_id")] != "w1" {
			t.Errorf("%s: got %v, want only w1", tc.name, got)
		}
		if withheld != tc.wantWithheld {
			t.Errorf("%s: withheld = %t, want %t", tc.name, withheld, tc.wantWithheld)
		}
	}
}

func TestAskDecisionSerializesConcurrentCallers(t *testing.T) {
	shared := &recordrelations.AskDecision{}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32

	makeReach := func() recordrelations.Reach {
		return recordrelations.Reach{
			Kinds:    recordrelations.AllKinds(),
			AskKinds: map[recordrelations.Kind]bool{recordrelations.ReviewKind: true},
			Ask:      shared,
			AdmitAsk: func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
				calls.Add(1)
				entered <- struct{}{}
				<-release
				return nil
			},
		}
	}

	r1 := makeReach()
	r2 := makeReach()
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[0] = r1.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns})
	}()

	<-entered
	secondDone := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(secondDone)
		errs[1] = r2.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns})
	}()

	select {
	case <-secondDone:
		t.Fatal("second caller returned while first AdmitAsk was still in flight")
	default:
	}

	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent CheckAskScope errors = %v, want [nil nil]", errs)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("AdmitAsk calls = %d, want 1", got)
	}
}
