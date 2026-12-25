package recordrelations_test

import (
	"context"
	"errors"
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
	// 3. Approved first decision covers the reviewed kinds for the whole call;
	// ordinary non-ask kinds never prompt, repeating an approved kind never re-prompts,
	// and a subsequent unreviewed ask kind asks once for only the new kind and its relations.
	var seenKinds [][]recordrelations.Kind
	var seenRels [][]recordrelations.Name
	approvedAsk := recordrelations.Reach{
		Kinds: recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{
			recordrelations.ReviewKind:  true,
			recordrelations.SandboxKind: true,
		},
		AdmitAsk: func(_ context.Context, kinds []recordrelations.Kind, rels []recordrelations.Name) error {
			seenKinds = append(seenKinds, slices.Clone(kinds))
			seenRels = append(seenRels, slices.Clone(rels))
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
	if err := approvedAsk.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.SandboxKind}, []recordrelations.Name{recordrelations.ReviewRuns, recordrelations.Processes}); err != nil {
		t.Fatalf("subsequent unreviewed ask kind should prompt once and succeed: %v", err)
	}
	if len(seenKinds) != 2 || !slices.Equal(seenKinds[1], []recordrelations.Kind{recordrelations.SandboxKind}) {
		t.Fatalf("ask calls after unreviewed follow-up = %v, want [[review] [sandbox]]", seenKinds)
	}
	if len(seenRels) != 2 || !slices.Equal(seenRels[1], []recordrelations.Name{recordrelations.Processes}) {
		t.Fatalf("ask rels after unreviewed follow-up = %v, want [[review_runs] [processes]]", seenRels)
	}
	// When pending is a strict subset and AdmitAsk refuses, the error names only the pending relation.
	subsetDeny := approvedAsk
	subsetDeny.AskKinds = map[recordrelations.Kind]bool{
		recordrelations.ReviewKind:       true,
		recordrelations.CoordinationKind: true,
	}
	subsetDeny.AdmitAsk = func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
		return recordrelations.ErrAskDenied
	}
	err := subsetDeny.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind, recordrelations.CoordinationKind}, []recordrelations.Name{recordrelations.ReviewRuns, recordrelations.Workers})
	var notAvail *recordrelations.NotAvailableError
	if !errors.As(err, &notAvail) || notAvail.Kind != recordrelations.CoordinationKind || notAvail.Relation != recordrelations.Workers {
		t.Fatalf("subset deny error = %v, want NotAvailableError{Kind: coordination, Relation: workers}", err)
	}
	// Shared AskDecision carries approved and denied decisions across separate Reach instances.
	shared := &recordrelations.AskDecision{}
	var sharedCalls int
	first := recordrelations.Reach{
		Kinds:    recordrelations.AllKinds(),
		AskKinds: map[recordrelations.Kind]bool{recordrelations.ReviewKind: true},
		Ask:      shared,
		AdmitAsk: func(context.Context, []recordrelations.Kind, []recordrelations.Name) error {
			sharedCalls++
			return nil
		},
	}
	second := first
	if err := first.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err != nil {
		t.Fatalf("first shared CheckAsk: %v", err)
	}
	if err := second.CheckAskScope(context.Background(), []recordrelations.Kind{recordrelations.ReviewKind}, []recordrelations.Name{recordrelations.ReviewRuns}); err != nil {
		t.Fatalf("second shared CheckAsk: %v", err)
	}
	if sharedCalls != 1 {
		t.Fatalf("shared ask calls = %d, want 1", sharedCalls)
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
