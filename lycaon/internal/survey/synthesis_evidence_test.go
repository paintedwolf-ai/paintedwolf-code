package survey

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
)

type countingCurator struct {
	calls        int
	lastSnapshot evidence.Ledger
	lastFocus    llm.CurationFocus
	lastBudget   int
}

func (c *countingCurator) Curate(_ context.Context, snapshot evidence.Ledger, focus llm.CurationFocus, budget int) (llm.CurationResult, error) {
	c.calls++
	c.lastSnapshot = snapshot
	c.lastFocus = focus
	c.lastBudget = budget
	handles := sortedLedgerHandles(snapshot)
	var selections []llm.MaterializedSelection
	for _, handle := range handles {
		rec := snapshot.Handles[handle]
		if rec.Kind == "worker_report" && len(rec.Body) > 0 && strings.HasPrefix(rec.Body[0], "objective: ") {
			selections = append(selections, llm.MaterializedSelection{
				Triple:     evidence.Triple{Path: rec.Path, Line: 1, Excerpt: rec.Body[0]},
				Resolution: evidence.Resolution{Handle: handle, Path: rec.Path, Line: 1},
				Lines:      append([]string(nil), rec.Body...),
			})
			break
		}
	}
	return llm.CurationResult{
		Selections: selections,
		Report:     llm.CurationReport{Selected: len(selections), Total: len(handles)},
	}, nil
}

type stubLedgerReader struct {
	ledgers map[string]evidence.Ledger
}

func (s stubLedgerReader) LoadLedger(_ context.Context, sessionID string) (evidence.Ledger, error) {
	if s.ledgers == nil {
		return evidence.InitLedger(), nil
	}
	return s.ledgers[sessionID], nil
}

func TestMaybeCurateSynthesisEvidencePassthroughUnderBudget(t *testing.T) {
	cur := &countingCurator{}
	out, err := MaybeCurateSynthesisEvidence(EvidenceInput{
		Ctx:             context.Background(),
		ParentSessionID: "parent",
		Envelopes: []WorkerEnvelope{{
			JobID:     "j1",
			AgentType: "scout",
			Body:      strings.Repeat("x", 100),
			Report:    WorkerReportSnapshot{LegStatus: "complete"},
		}},
		MergedBytes: 100,
		WorkerCount: 1,
		Reader:      stubLedgerReader{},
		Curator:     cur,
		AllowCurate: true,
	})
	testutil.FailErr(t, "MaybeCurateSynthesisEvidence failed", err)
	if out.Curated || out.EvidenceDigest != "" {
		t.Fatalf("expected passthrough: %+v", out)
	}
	if cur.calls != 0 {
		t.Fatalf("Curate calls = %d want 0", cur.calls)
	}
}

func TestMaybeCurateSynthesisEvidenceOneCurateOverBudget(t *testing.T) {
	cur := &countingCurator{}
	block := "route-map-body:" + strings.Repeat("x", SynthesisEvidenceBudget+1)
	out, err := MaybeCurateSynthesisEvidence(EvidenceInput{
		Ctx:             context.Background(),
		ParentSessionID: "parent",
		Envelopes: []WorkerEnvelope{{
			JobID:     "j1",
			AgentType: "scout",
			Body:      block,
			Report:    WorkerReportSnapshot{LegStatus: "complete", ObjectivesMet: []string{"mapped routes"}},
		}},
		MergedBytes:    len(block),
		WorkerCount:    1,
		Reader:         stubLedgerReader{},
		Curator:        cur,
		AllowCurate:    true,
		TopologyOutput: block,
	})
	testutil.FailErr(t, "curate synthesis evidence", err)
	if cur.calls != 1 {
		t.Fatalf("Curate calls = %d want 1", cur.calls)
	}
	if cur.lastBudget != SynthesisCurateBudget {
		t.Fatalf("Curate budget = %d want %d", cur.lastBudget, SynthesisCurateBudget)
	}
	if cur.lastFocus.Tool != "synthesis" || cur.lastFocus.View != "batch" || cur.lastFocus.Target != "parent" {
		t.Fatalf("unexpected focus header: %+v", cur.lastFocus)
	}
	if !strings.Contains(cur.lastFocus.Task, "mapped routes") {
		t.Fatalf("focus task missing worker objective: %q", cur.lastFocus.Task)
	}
	bodyRec, ok := cur.lastSnapshot.Handles["worker-j1-body"]
	if !ok || len(bodyRec.Body) == 0 || !strings.HasPrefix(bodyRec.Body[0], "body: route-map-body:") {
		t.Fatalf("snapshot missing worker-j1-body with worker text: %+v", bodyRec)
	}
	objRec, ok := cur.lastSnapshot.Handles["worker-j1-objective-1"]
	if !ok || len(objRec.Body) == 0 || objRec.Body[0] != "objective: mapped routes" {
		t.Fatalf("snapshot missing worker-j1-objective-1: %+v", objRec)
	}
	if !out.Curated {
		t.Fatalf("expected curated output: %+v", out)
	}
	for _, want := range []string{
		"## Evidence digest (curated)",
		"Workers: scout/j1",
		"[worker-j1-objective-1] — objective: mapped routes",
		"selected/total: 1/2",
	} {
		if !strings.Contains(out.EvidenceDigest, want) {
			t.Fatalf("evidence digest missing %q:\n%s", want, out.EvidenceDigest)
		}
	}
	if len(out.TopologyOutput) > SynthesisTopologyTailBytes+32 {
		t.Fatalf("topology tail not truncated: len=%d", len(out.TopologyOutput))
	}
}

func TestBuildSynthesisSnapshotSurveyOnlyChildLedger(t *testing.T) {
	child := evidence.AssembleLedger([]evidence.Record{
		{Handle: "grep#1", Kind: "grep", Survey: true, Path: "a.go", Body: []string{"line"}},
		{Handle: "read#1", Kind: "read", Survey: false, Path: "b.go", Body: []string{"literal"}},
	})
	reader := stubLedgerReader{ledgers: map[string]evidence.Ledger{"child-1": child}}
	snapshot, stats, err := BuildSynthesisSnapshot(context.Background(), SnapshotInput{
		Envelopes: []WorkerEnvelope{{
			JobID:          "j1",
			ChildSessionID: "child-1",
			AgentType:      "scout",
			Report:         WorkerReportSnapshot{LegStatus: "complete"},
		}},
		MergedBytes: 100,
		WorkerCount: 1,
		Reader:      reader,
	})
	testutil.FailErr(t, "BuildSynthesisSnapshot failed", err)
	if stats.WorkerCount != 1 {
		t.Fatalf("worker count = %d", stats.WorkerCount)
	}
	var grepSeen, literalRead bool
	for _, rec := range snapshot.Handles {
		if rec.Kind == "grep" && rec.Survey {
			grepSeen = true
		}
		if rec.Kind == "read" {
			literalRead = true
		}
	}
	if !grepSeen {
		t.Fatal("expected survey grep handle in snapshot")
	}
	if literalRead {
		t.Fatal("literal read must not enter synthesis snapshot")
	}
}

var _ guidance.EvidenceLedgerReader = stubLedgerReader{}
