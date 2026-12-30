package guidance_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type staticCloseoutReader struct {
	ledgers map[string]evidence.Ledger
	legs    []guidance.EvidenceLeg
}

func (r staticCloseoutReader) LoadLedger(_ context.Context, sessionID string) (evidence.Ledger, error) {
	return r.ledgers[sessionID], nil
}

func (r staticCloseoutReader) WorkerLegs(_ context.Context, _ string, _ time.Time) ([]guidance.EvidenceLeg, error) {
	return r.legs, nil
}

func (r staticCloseoutReader) WatchMatches(_ context.Context, _ string, _ time.Time) ([]string, error) {
	return nil, nil
}

func makeScopeReadRecord(handle, path string) evidence.Record {
	return evidence.Record{
		Handle:     handle,
		Kind:       "read",
		SourceTool: "read",
		Shape:      evidence.ShapeFileRegion,
		Path:       path,
		Body:       []string{"1|line one", "2|line two"},
		LineRanges: []evidence.LineRange{{Start: 1, End: 2}},
	}
}

func makeScopeFetchRecord(handle, rawURL string) evidence.Record {
	return evidence.Record{
		Handle:     handle,
		Kind:       "web_fetch",
		SourceTool: "web_fetch",
		Shape:      evidence.ShapeURL,
		URL:        rawURL,
		Body:       []string{"fetched content"},
	}
}

func assertCloseoutScoped(
	t *testing.T,
	label string,
	g *api.CitationGrounding,
	report guidance.CoordinatorCompletionReport,
	allowedHandles map[string]bool,
	allowedPaths map[string]bool,
	allowedURLs map[string]bool,
) {
	t.Helper()
	for _, ref := range report.CitedEvidence {
		if ref.Evidence != "" && !allowedHandles[ref.Evidence] {
			t.Fatalf("%s: report cited handle %q outside allowed set %v", label, ref.Evidence, allowedHandles)
		}
		if ref.Path != "" && !allowedPaths[ref.Path] {
			t.Fatalf("%s: report cited path %q outside allowed set %v", label, ref.Path, allowedPaths)
		}
	}
	for _, u := range report.CitedURLs {
		if !allowedURLs[u] {
			t.Fatalf("%s: report cited URL %q outside allowed set %v", label, u, allowedURLs)
		}
	}
	if g == nil {
		if len(allowedHandles) > 0 {
			t.Fatalf("%s: expected non-nil grounding when allowed handles %v are present", label, allowedHandles)
		}
		return
	}
	for _, ref := range g.CitedEvidence {
		if ref.Handle != "" && !allowedHandles[ref.Handle] {
			t.Fatalf("%s: grounding cited handle %q outside allowed set %v", label, ref.Handle, allowedHandles)
		}
		if ref.Path != "" && !allowedPaths[ref.Path] {
			t.Fatalf("%s: grounding cited path %q outside allowed set %v", label, ref.Path, allowedPaths)
		}
	}
	for _, u := range g.CitedURLs {
		if !allowedURLs[u] {
			t.Fatalf("%s: grounding cited URL %q outside allowed set %v", label, u, allowedURLs)
		}
	}
	for _, rec := range g.EvidenceRecords {
		if rec.Handle != "" && !allowedHandles[rec.Handle] {
			t.Fatalf("%s: evidence_records handle %q outside allowed set %v", label, rec.Handle, allowedHandles)
		}
		if rec.Path != "" && !allowedPaths[rec.Path] {
			t.Fatalf("%s: evidence_records path %q outside allowed set %v", label, rec.Path, allowedPaths)
		}
	}
	for _, p := range g.ObservedPathsSample {
		if !allowedPaths[p] {
			t.Fatalf("%s: observed_paths_sample %q outside allowed set %v", label, p, allowedPaths)
		}
	}
	for _, u := range g.ObservedURLsSample {
		if !allowedURLs[u] {
			t.Fatalf("%s: observed_urls_sample %q outside allowed set %v", label, u, allowedURLs)
		}
	}
}

func assertCloseoutHostAttached(
	t *testing.T,
	label string,
	g *api.CitationGrounding,
	report guidance.CoordinatorCompletionReport,
	currentHandles map[string]bool,
	recordByHandle map[string]evidence.Record,
) {
	t.Helper()
	if len(currentHandles) == 0 {
		return
	}
	if g == nil {
		t.Fatalf("%s: expected grounding for %d current-turn handle(s)", label, len(currentHandles))
	}
	if g.EvidenceRecordCount != len(currentHandles) {
		t.Fatalf("%s: evidence_record_count = %d, want %d", label, g.EvidenceRecordCount, len(currentHandles))
	}
	// Every current-turn handle fits under maxWireEvidenceRecords (24) in these trials.
	recordsByHandle := make(map[string]api.CitationGroundingEvidenceRecord, len(g.EvidenceRecords))
	for _, rec := range g.EvidenceRecords {
		recordsByHandle[rec.Handle] = rec
	}
	for h := range currentHandles {
		wantRec := recordByHandle[h]
		gotRec, ok := recordsByHandle[h]
		if !ok {
			t.Fatalf("%s: current-turn handle %q missing from evidence_records (%+v)", label, h, g.EvidenceRecords)
		}
		if gotRec.Path != wantRec.Path {
			t.Fatalf("%s: evidence_records[%q].Path = %q, want %q", label, h, gotRec.Path, wantRec.Path)
		}
	}
	// BindObservedSample attaches up to ObservedSampleCap (12) distinct observed paths.
	citedByPath := make(map[string]api.CitationGroundingCitedEvidence, len(g.CitedEvidence))
	for _, ref := range g.CitedEvidence {
		citedByPath[ref.Path] = ref
	}
	reportPaths := make(map[string]bool, len(report.CitedEvidence))
	for _, ref := range report.CitedEvidence {
		reportPaths[ref.Path] = true
	}
	fileReadCount := 0
	for h := range currentHandles {
		wantRec := recordByHandle[h]
		if wantRec.Path == "" {
			continue
		}
		fileReadCount++
		if fileReadCount > guidance.ObservedSampleCap {
			continue
		}
		gotRef, ok := citedByPath[wantRec.Path]
		if !ok {
			t.Fatalf("%s: current-turn read %q (%q) missing from grounding cited_evidence (%+v)", label, h, wantRec.Path, g.CitedEvidence)
		}
		if gotRef.Handle != h {
			t.Fatalf("%s: cited_evidence[%q].Handle = %q, want %q", label, wantRec.Path, gotRef.Handle, h)
		}
		if !reportPaths[wantRec.Path] {
			t.Fatalf("%s: current-turn read path %q missing from report cited_evidence (%+v)", label, wantRec.Path, report.CitedEvidence)
		}
	}
	if fileReadCount > 0 && len(g.EvidenceRecords) == 0 {
		t.Fatalf("%s: expected non-empty evidence_records when current turn has %d file read(s)", label, fileReadCount)
	}
}

func assertCloseoutExplicitCitationsPreserved(
	t *testing.T,
	label string,
	g *api.CitationGrounding,
	citedHandles []string,
	recordByHandle map[string]evidence.Record,
) {
	t.Helper()
	if len(citedHandles) == 0 {
		return
	}
	if g == nil {
		t.Fatalf("%s: expected grounding for %d explicitly cited handle(s)", label, len(citedHandles))
	}
	citedByHandle := make(map[string]api.CitationGroundingCitedEvidence, len(g.CitedEvidence))
	for _, ref := range g.CitedEvidence {
		citedByHandle[ref.Handle] = ref
	}
	recordsByHandle := make(map[string]api.CitationGroundingEvidenceRecord, len(g.EvidenceRecords))
	for _, rec := range g.EvidenceRecords {
		recordsByHandle[rec.Handle] = rec
	}
	for _, h := range citedHandles {
		wantRec := recordByHandle[h]
		gotRef, ok := citedByHandle[h]
		if !ok {
			t.Fatalf("%s: explicitly cited handle %q missing from grounding cited_evidence (%+v)", label, h, g.CitedEvidence)
		}
		if gotRef.Path != wantRec.Path {
			t.Fatalf("%s: grounding cited_evidence[%q].Path = %q, want %q", label, h, gotRef.Path, wantRec.Path)
		}
		gotRec, ok := recordsByHandle[h]
		if !ok {
			t.Fatalf("%s: explicitly cited handle %q missing from grounding evidence_records (%+v)", label, h, g.EvidenceRecords)
		}
		if gotRec.Path != wantRec.Path {
			t.Fatalf("%s: grounding evidence_records[%q].Path = %q, want %q", label, h, gotRec.Path, wantRec.Path)
		}
	}
}

func closeoutScopeAllowed(
	currentHandles map[string]bool,
	recordByHandle map[string]evidence.Record,
	extra []string,
) (map[string]bool, map[string]bool, map[string]bool) {
	handles := make(map[string]bool, len(currentHandles)+len(extra))
	paths := map[string]bool{}
	urls := map[string]bool{}
	add := func(h string) {
		handles[h] = true
		if rec, ok := recordByHandle[h]; ok {
			if rec.Path != "" {
				paths[rec.Path] = true
			}
			if rec.URL != "" {
				urls[rec.URL] = true
			}
		}
	}
	for h := range currentHandles {
		add(h)
	}
	for _, h := range extra {
		add(h)
	}
	return handles, paths, urls
}

type closeoutScopeTrial struct {
	history        []api.Message
	ledgers        map[string]evidence.Ledger
	legs           []guidance.EvidenceLeg
	recordByHandle map[string]evidence.Record
	priorHandles   []string
	currentHandles map[string]bool
}

func buildCloseoutScopeTrial(trial int) (closeoutScopeTrial, *rand.Rand) {
	rng := rand.New(rand.NewPCG(20261206, uint64(0x15+trial)))
	priorTurns := 1 + rng.IntN(3)
	var (
		history        []api.Message
		coordRecords   []evidence.Record
		recordByHandle = map[string]evidence.Record{}
		priorHandles   []string
		currentHandles = map[string]bool{}
		handleSeq      = 0
	)

	addObs := func(inCurrent bool) string {
		handleSeq++
		var rec evidence.Record
		if rng.IntN(4) == 0 {
			h := fmt.Sprintf("web_fetch#%d", handleSeq)
			rec = makeScopeFetchRecord(h, fmt.Sprintf("https://example.test/t%d/%d", trial, handleSeq))
		} else {
			h := fmt.Sprintf("read#%d", handleSeq)
			rec = makeScopeReadRecord(h, fmt.Sprintf("pkg/t%d/file_%d.go", trial, handleSeq))
		}
		coordRecords = append(coordRecords, rec)
		recordByHandle[rec.Handle] = rec
		if inCurrent {
			currentHandles[rec.Handle] = true
		} else {
			priorHandles = append(priorHandles, rec.Handle)
		}
		return rec.Handle
	}

	ts := int64(100)
	for turn := range priorTurns {
		ts += 10
		history = append(history, api.Message{
			ID:        fmt.Sprintf("u-prior-%d", turn),
			Role:      api.MessageRoleUser,
			Content:   fmt.Sprintf("prior request %d", turn),
			CreatedAt: time.Unix(ts, 0).UTC(),
		})
		nTools := rng.IntN(4)
		for j := range nTools {
			nHandles := 1 + rng.IntN(2)
			hs := make([]string, 0, nHandles)
			for range nHandles {
				hs = append(hs, addObs(false))
			}
			history = append(history, api.Message{
				ID:              fmt.Sprintf("t-prior-%d-%d", turn, j),
				Role:            api.MessageRoleTool,
				EvidenceHandles: hs,
				ToolResult:      &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"},
			})
		}
	}

	ts += 10
	history = append(history, api.Message{
		ID:        "u-current",
		Role:      api.MessageRoleUser,
		Content:   "current request",
		CreatedAt: time.Unix(ts, 0).UTC(),
	})
	nCurrentTools := rng.IntN(4)
	for j := range nCurrentTools {
		nHandles := 1 + rng.IntN(2)
		hs := make([]string, 0, nHandles)
		for range nHandles {
			hs = append(hs, addObs(true))
		}
		history = append(history, api.Message{
			ID:              fmt.Sprintf("t-cur-%d", j),
			Role:            api.MessageRoleTool,
			EvidenceHandles: hs,
			ToolResult:      &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"},
		})
	}

	ledgers := map[string]evidence.Ledger{
		"parent": evidence.AssembleLedger(coordRecords),
	}
	var legs []guidance.EvidenceLeg
	if rng.IntN(2) == 1 {
		legRec := makeScopeReadRecord("read#1", fmt.Sprintf("worker/t%d/out.go", trial))
		ledgers["child-1"] = evidence.AssembleLedger([]evidence.Record{legRec})
		legs = append(legs, guidance.EvidenceLeg{ChildSessionID: "child-1", LegID: "leg-1"})
		nsHandle := "leg-1:read#1"
		legRec.Handle = nsHandle
		recordByHandle[nsHandle] = legRec
		currentHandles[nsHandle] = true
	}

	return closeoutScopeTrial{
		history:        history,
		ledgers:        ledgers,
		legs:           legs,
		recordByHandle: recordByHandle,
		priorHandles:   priorHandles,
		currentHandles: currentHandles,
	}, rng
}

func runCloseoutScopeLockfileScenario(t *testing.T) {
	t.Helper()
	lockRec := makeScopeReadRecord("read#1", "deps.lock")
	priorURLRec := makeScopeFetchRecord("web_fetch#1", "https://prior.example.test/old")
	curRec := makeScopeReadRecord("read#2", "logic.go")
	curURLRec := makeScopeFetchRecord("web_fetch#2", "https://current.example.test/new")
	history := []api.Message{
		{ID: "u0", Role: api.MessageRoleUser, Content: "Check dependencies", CreatedAt: time.Unix(100, 0).UTC()},
		{ID: "t0", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#1", "web_fetch#1"}, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"}},
		{ID: "u1", Role: api.MessageRoleUser, Content: "Walk through logic.go", CreatedAt: time.Unix(200, 0).UTC()},
		{ID: "t1", Role: api.MessageRoleTool, EvidenceHandles: []string{"read#2", "web_fetch#2"}, ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Tool: "read"}},
	}
	reader := staticCloseoutReader{
		ledgers: map[string]evidence.Ledger{"parent": evidence.AssembleLedger([]evidence.Record{lockRec, priorURLRec, curRec, curURLRec})},
	}
	ev, err := guidance.UnionCloseoutEvidence(context.Background(), reader, "parent", history)
	testutil.FailErr(t, "union closeout evidence", err)

	curOnlyHandles := map[string]bool{"read#2": true, "web_fetch#2": true}
	curOnlyPaths := map[string]bool{"logic.go": true}
	curOnlyURLs := map[string]bool{"https://current.example.test/new": true}
	curRecords := map[string]evidence.Record{"read#2": curRec, "web_fetch#2": curURLRec}

	attachedReport, attachedGrounding := ev.BindCurrentSample(
		guidance.CoordinatorCompletionReport{Synthesis: "Walkthrough summary."},
		evidence.CitationRoots{},
	)
	assertCloseoutScoped(t, "bind_current_sample", attachedGrounding, attachedReport, curOnlyHandles, curOnlyPaths, curOnlyURLs)
	assertCloseoutHostAttached(t, "bind_current_sample", attachedGrounding, attachedReport, curOnlyHandles, curRecords)

	draft := guidance.ParseCloseoutDraft("Walkthrough in [read#99:1].", guidance.DraftParseOptions(evidence.CitationRoots{}, ev.Ledger))
	retainedReport, retainedGrounding := guidance.AssembleRetainedCloseout(
		evidence.CitationRoots{}, "implement_synthesis", ev, draft, nil, policycode.SynthHandleNotInLegs.String(), 1,
	)
	assertCloseoutScoped(t, "retained_fallback", retainedGrounding, retainedReport, curOnlyHandles, curOnlyPaths, curOnlyURLs)
	assertCloseoutHostAttached(t, "retained_fallback", retainedGrounding, retainedReport, curOnlyHandles, curRecords)

	// Explicitly citing the earlier lockfile and prior URL must preserve them in grounding.
	explicitReport := guidance.CoordinatorCompletionReport{
		Synthesis:     "Walkthrough referencing earlier lockfile and docs.",
		CitedEvidence: []guidance.CoordinatorCitedEvidence{{Evidence: "read#1", Path: "deps.lock", Line: 1}},
		CitedURLs:     []string{"https://prior.example.test/old"},
	}
	explicitEval := guidance.EvaluateCloseoutCitations(evidence.CitationRoots{}, "implement_synthesis", explicitReport, ev)
	explicitGrounding := guidance.BuildCloseoutCitationGrounding(evidence.CitationRoots{}, "implement_synthesis", explicitReport, ev, explicitEval)
	allRecords := map[string]evidence.Record{"read#1": lockRec, "web_fetch#1": priorURLRec, "read#2": curRec, "web_fetch#2": curURLRec}
	explicitHandles, explicitPaths, explicitURLs := closeoutScopeAllowed(curOnlyHandles, allRecords, []string{"read#1", "web_fetch#1"})
	assertCloseoutScoped(t, "explicit_prior_citation", explicitGrounding, explicitReport, explicitHandles, explicitPaths, explicitURLs)
	assertCloseoutExplicitCitationsPreserved(t, "explicit_prior_citation", explicitGrounding, []string{"read#1"}, allRecords)
	if !slices.Contains(explicitGrounding.CitedURLs, "https://prior.example.test/old") {
		t.Fatalf("explicit prior URL missing from grounding.CitedURLs: %v", explicitGrounding.CitedURLs)
	}
}

func runCloseoutScopeGeneratedTrial(t *testing.T, trial int) {
	t.Helper()
	tc, rng := buildCloseoutScopeTrial(trial)
	ev, err := guidance.UnionCloseoutEvidence(context.Background(), staticCloseoutReader{ledgers: tc.ledgers, legs: tc.legs}, "parent", tc.history)
	testutil.FailErr(t, "union closeout evidence", err)

	// 1. Host-attached sample (no reply citations): strictly current turn,
	// and every current-turn observation under the cap is present.
	curHandles, curPaths, curURLs := closeoutScopeAllowed(tc.currentHandles, tc.recordByHandle, nil)
	boundReport, boundGrounding := ev.BindCurrentSample(
		guidance.CoordinatorCompletionReport{Synthesis: "Host-attached summary."},
		evidence.CitationRoots{},
	)
	assertCloseoutScoped(t, "BindCurrentSample", boundGrounding, boundReport, curHandles, curPaths, curURLs)
	assertCloseoutHostAttached(t, "BindCurrentSample", boundGrounding, boundReport, tc.currentHandles, tc.recordByHandle)

	// 2. Explicit citations (mix of optional prior + current handles).
	var cited []guidance.CoordinatorCitedEvidence
	var citedHandles []string
	for _, h := range tc.priorHandles {
		if rng.IntN(3) == 0 {
			rec := tc.recordByHandle[h]
			if rec.Path != "" {
				cited = append(cited, guidance.CoordinatorCitedEvidence{Evidence: h, Path: rec.Path, Line: 1})
				citedHandles = append(citedHandles, h)
			}
		}
	}
	for _, h := range slices.Sorted(maps.Keys(tc.currentHandles)) {
		if rng.IntN(3) == 0 {
			rec := tc.recordByHandle[h]
			if rec.Path != "" {
				cited = append(cited, guidance.CoordinatorCitedEvidence{Evidence: h, Path: rec.Path, Line: 1})
				citedHandles = append(citedHandles, h)
			}
		}
	}
	report := guidance.CoordinatorCompletionReport{
		Synthesis:     "Grounded reply.",
		CitedEvidence: cited,
	}
	eval := guidance.EvaluateCloseoutCitations(evidence.CitationRoots{}, "implement_synthesis", report, ev)
	grounding := guidance.BuildCloseoutCitationGrounding(evidence.CitationRoots{}, "implement_synthesis", report, ev, eval)
	allHandles, allPaths, allURLs := closeoutScopeAllowed(tc.currentHandles, tc.recordByHandle, citedHandles)
	assertCloseoutScoped(t, "BuildCloseoutCitationGrounding", grounding, report, allHandles, allPaths, allURLs)
	assertCloseoutExplicitCitationsPreserved(t, "BuildCloseoutCitationGrounding", grounding, citedHandles, tc.recordByHandle)

	// 3. Retained closeout fallback with an unresolved citation: attaches only current turn.
	draft := guidance.ParseCloseoutDraft("Fallback answer [read#9999:1].", guidance.DraftParseOptions(evidence.CitationRoots{}, ev.Ledger))
	retReport, retGrounding := guidance.AssembleRetainedCloseout(
		evidence.CitationRoots{}, "implement_synthesis", ev, draft, nil, policycode.SynthHandleNotInLegs.String(), 1,
	)
	assertCloseoutScoped(t, "AssembleRetainedCloseout", retGrounding, retReport, curHandles, curPaths, curURLs)
	assertCloseoutHostAttached(t, "AssembleRetainedCloseout", retGrounding, retReport, tc.currentHandles, tc.recordByHandle)
}

// TestCloseoutReferencesScopeInvariant proves I5: for any ledger and history,
// the references a closeout attaches or samples are observations from the
// current turn or handles the reply cites.
func TestCloseoutReferencesScopeInvariant(t *testing.T) {
	t.Parallel()

	// First instance: earlier lockfile read before the current user turn must
	// never be attached or sampled unless explicitly cited.
	t.Run("earlier_lockfile_excluded_unless_cited", func(t *testing.T) {
		t.Parallel()
		runCloseoutScopeLockfileScenario(t)
	})

	for trial := range 48 {
		t.Run(fmt.Sprintf("generated_%02d", trial), func(t *testing.T) {
			t.Parallel()
			runCloseoutScopeGeneratedTrial(t, trial)
		})
	}
}
