package guidance

import (
	"crypto/sha256"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/pkg/api"
)

// A producer that stated nothing completed — callers read Resolution rather than
// testing the zero value themselves.
func TestToolResultFactsResolutionIsTotal(t *testing.T) {
	if got := (ToolResultFacts{}).Resolution(); got != api.ToolResultOutcomeCompleted {
		t.Fatalf("zero Resolution = %q want completed", got)
	}
	if !(ToolResultFacts{}).Succeeded() {
		t.Fatal("zero facts must read as succeeded")
	}
	if (ToolResultFacts{Outcome: api.ToolResultOutcomeError}).Succeeded() {
		t.Fatal("a stated error must not read as succeeded")
	}
	if !(ToolResultFacts{Outcome: api.ToolResultOutcomeError}).UnstatedNonSuccess() {
		t.Fatal("error without a code is unstated")
	}
	if (ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(policycode.ToolOwnerFailed)).UnstatedNonSuccess() {
		t.Fatal("error with a code is stated")
	}
	if (ToolResultFacts{}).UnstatedNonSuccess() {
		t.Fatal("completed facts are not unstated non-success")
	}
}

// Merging is order-independent so producers may state their facts in any order:
// a refusal outranks an error because the call never ran, and either outranks a
// completion.
func TestToolResultFactsOutcomeMergeIsOrderIndependent(t *testing.T) {
	all := []api.ToolResultOutcome{
		api.ToolResultOutcomeCompleted,
		api.ToolResultOutcomeError,
		api.ToolResultOutcomeRejected,
	}
	for _, a := range all {
		for _, b := range all {
			forward := ToolResultFacts{Outcome: a}.WithOutcome(b).Resolution()
			backward := ToolResultFacts{Outcome: b}.WithOutcome(a).Resolution()
			if forward != backward {
				t.Fatalf("merge(%q,%q) = %q but merge(%q,%q) = %q", a, b, forward, b, a, backward)
			}
		}
	}
	got := ToolResultFacts{Outcome: api.ToolResultOutcomeError}.
		WithOutcome(api.ToolResultOutcomeRejected).
		WithOutcome(api.ToolResultOutcomeCompleted).
		Resolution()
	if got != api.ToolResultOutcomeRejected {
		t.Fatalf("resolution = %q want rejected to win", got)
	}
}

func TestToolResultFactsCodesKeepOrderAndDropRepeats(t *testing.T) {
	facts := ToolResultFacts{}.
		WithCode(policycode.ToolArgsInvalid).
		WithCode(policycode.ToolOutputTruncated).
		WithCode(policycode.ToolArgsInvalid).
		WithCode(policycode.Code{})
	if len(facts.Codes) != 2 {
		t.Fatalf("codes = %v want the two distinct codes", facts.Codes)
	}
	if facts.Codes[0] != policycode.ToolArgsInvalid || facts.Codes[1] != policycode.ToolOutputTruncated {
		t.Fatalf("codes = %v want raise order", facts.Codes)
	}
	if !facts.HasCode(policycode.ToolOutputTruncated) || facts.HasCode(policycode.McpToolError) {
		t.Fatal("HasCode disagrees with the raised set")
	}
	if facts.PrimaryCode() != policycode.ToolArgsInvalid {
		t.Fatalf("primary = %q", facts.PrimaryCode())
	}
}

// Facts pass by value, so a producer cannot reach back into a caller's copy.
func TestToolResultFactsWithCodeDoesNotMutateTheReceiver(t *testing.T) {
	base := ToolResultFacts{}.WithCode(policycode.ToolArgsInvalid)
	left := base.WithCode(policycode.ToolOutputTruncated)
	right := base.WithCode(policycode.McpToolError)
	if len(base.Codes) != 1 {
		t.Fatalf("base codes = %v want untouched", base.Codes)
	}
	if left.HasCode(policycode.McpToolError) || right.HasCode(policycode.ToolOutputTruncated) {
		t.Fatalf("branches share backing storage: left=%v right=%v", left.Codes, right.Codes)
	}
}

func TestToolResultFactsMergeFoldsOutcomeAndCodes(t *testing.T) {
	tool := ToolResultFacts{Outcome: api.ToolResultOutcomeError}.WithCode(policycode.SandboxTryWriteRoot)
	enriched := ToolResultFacts{}.WithCode(policycode.SpecPostureProgress)
	merged := tool.Merge(enriched)
	if merged.Resolution() != api.ToolResultOutcomeError {
		t.Fatalf("resolution = %q want the decisive outcome kept", merged.Resolution())
	}
	if len(merged.Codes) != 2 || merged.Codes[0] != policycode.SandboxTryWriteRoot {
		t.Fatalf("codes = %v want both, tool first", merged.Codes)
	}
}

func TestNewRefusalCarriesItsCodeAndFallsBackToIt(t *testing.T) {
	r := NewRefusal(policycode.ProgressMissing, "Rejected: no checklist yet")
	if r.Code() != policycode.ProgressMissing {
		t.Fatalf("code = %q", r.Code())
	}
	if r.Facts.Resolution() != api.ToolResultOutcomeRejected {
		t.Fatalf("resolution = %q want rejected", r.Facts.Resolution())
	}
	bare := NewRefusal(policycode.ProgressMissing, "")
	if bare.Body != "PROGRESS_MISSING" {
		t.Fatalf("body = %q want the code as the fallback body", bare.Body)
	}
}

func TestRefusalFromErrorOnlyMatchesRefusals(t *testing.T) {
	if _, ok := RefusalFromError(nil); ok {
		t.Fatal("nil is not a refusal")
	}
	if _, ok := RefusalFromError(errNotARefusal{}); ok {
		t.Fatal("an ordinary failure is not a refusal")
	}
	got, ok := RefusalFromError(NewRefusal(policycode.ToolArgsInvalid, "body"))
	if !ok || got.Code() != policycode.ToolArgsInvalid {
		t.Fatalf("RefusalFromError did not recover the refusal: %v %v", got, ok)
	}
}

type errNotARefusal struct{}

func (errNotARefusal) Error() string { return "dial tcp: connection refused" }

func TestWorkflowAdvancementSurvivesFactEnrichmentWithoutSharingProducerState(t *testing.T) {
	declared := false
	merged := (ToolResultFacts{}).Merge(ToolResultFacts{WorkflowAdvanced: &declared})
	declared = true
	if merged.WorkflowAdvanced == nil || *merged.WorkflowAdvanced {
		t.Fatal("producer mutation changed captured advancement")
	}
	enriched := merged.Merge((ToolResultFacts{}).WithCode(policycode.ToolOutputTruncated))
	if enriched.WorkflowAdvanced == nil || *enriched.WorkflowAdvanced {
		t.Fatal("enrichment discarded neutral advancement")
	}
	advanced := true
	next := enriched.Merge(ToolResultFacts{WorkflowAdvanced: &advanced})
	if next.WorkflowAdvanced == nil || !*next.WorkflowAdvanced {
		t.Fatal("explicit advancement was lost")
	}
}

func TestPythonReferenceObservationsDeduplicateExecution(t *testing.T) {
	first := PythonReferencePlaces{ExecutionID: "first", StreamReferences: map[string]struct{}{"original": {}}}
	second := PythonReferencePlaces{ExecutionID: "second"}
	original := ToolResultFacts{}.WithPythonReferencePlaces(first)
	got := original.WithPythonReferencePlaces(PythonReferencePlaces{ExecutionID: "first"}, second, second)
	if len(original.PythonUnresolvedPlaces) != 1 || len(got.PythonUnresolvedPlaces) != 2 ||
		got.PythonUnresolvedPlaces[0].ExecutionID != "first" || got.PythonUnresolvedPlaces[1].ExecutionID != "second" {
		t.Fatal("combining repeated executions changed ordering or multiplied observations")
	}
	if _, ok := got.PythonUnresolvedPlaces[0].StreamReferences["original"]; !ok {
		t.Fatal("duplicate execution replaced its first observation")
	}
}

func TestSourceNavObservationMergePreservesEarlierDeadline(t *testing.T) {
	t1 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(25 * time.Millisecond)

	// Deadline-only observation merged with a later observation must keep t1 (not drop or extend).
	deadlineOnly := SourceNavObservation{CaptureDeadline: t1}
	later := SourceNavObservation{
		InvocationID:    "inv-1",
		CaptureDeadline: t2,
		Reads:           []SourceNavReadWindow{{Path: "a.go", FirstLine: 1, LastLine: 5}},
	}
	merged := deadlineOnly.Merge(later)
	if !merged.CaptureDeadline.Equal(t1) || len(merged.Reads) != 1 {
		t.Fatalf("deadline-only merge = %+v, want deadline=%v and 1 read", merged, t1)
	}

	// Reverse order and equal InvocationID must also preserve earlier deadline without extending.
	rev := later.Merge(deadlineOnly)
	if !rev.CaptureDeadline.Equal(t1) {
		t.Fatalf("reverse deadline merge = %v, want %v", rev.CaptureDeadline, t1)
	}
	dup := SourceNavObservation{InvocationID: "inv-1", CaptureDeadline: t2, Reads: later.Reads}.
		Merge(SourceNavObservation{InvocationID: "inv-1", CaptureDeadline: t1, Reads: later.Reads})
	if !dup.CaptureDeadline.Equal(t1) {
		t.Fatalf("equal-invocation merge = %v, want %v", dup.CaptureDeadline, t1)
	}
}

func TestSourceNavObservationMergePreservesCaptureWorkElapsed(t *testing.T) {
	empty := SourceNavObservation{CaptureWorkElapsed: 7 * time.Millisecond}
	one := SourceNavObservation{
		InvocationID:       "inv-1",
		CaptureWorkElapsed: 11 * time.Millisecond,
		Reads:              []SourceNavReadWindow{{Path: "a.go", FirstLine: 1, LastLine: 5}},
	}
	two := SourceNavObservation{
		InvocationID:       "inv-2",
		CaptureWorkElapsed: 9 * time.Millisecond,
		Reads:              []SourceNavReadWindow{{Path: "b.go", FirstLine: 1, LastLine: 5}},
	}
	if got := empty.Merge(one).CaptureWorkElapsed; got != 11*time.Millisecond {
		t.Fatalf("empty.Merge(one) elapsed = %v, want 11ms", got)
	}
	if got := one.Merge(empty).CaptureWorkElapsed; got != 11*time.Millisecond {
		t.Fatalf("one.Merge(empty) elapsed = %v, want 11ms", got)
	}
	dup := one.Merge(SourceNavObservation{
		InvocationID:       "inv-1",
		CaptureWorkElapsed: 15 * time.Millisecond,
		Reads:              one.Reads,
	})
	if dup.CaptureWorkElapsed != 15*time.Millisecond {
		t.Fatalf("duplicate-invocation merge elapsed = %v, want 15ms", dup.CaptureWorkElapsed)
	}
	if got := one.Merge(two).CaptureWorkElapsed; got != 20*time.Millisecond {
		t.Fatalf("distinct-invocation merge elapsed = %v, want 20ms", got)
	}
}

func TestSourceNavObservationSameInvocationAreaMerge(t *testing.T) {
	base := SourceNavObservation{
		InvocationID:       "inv-area",
		CaptureWorkElapsed: 6 * time.Millisecond,
		AreaReads: []SourceNavAreaRead{{
			RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/a.go",
			Revision: "sha-same", FirstLine: 1, LastLine: 10, ObservedLines: 10,
		}},
	}

	// 1. Distinct spans of the same file are both preserved.
	otherSpan := SourceNavObservation{
		InvocationID:       "inv-area",
		CaptureWorkElapsed: 8 * time.Millisecond,
		AreaReads: []SourceNavAreaRead{{
			RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/a.go",
			Revision: "sha-same", FirstLine: 20, LastLine: 30, ObservedLines: 11,
		}},
	}
	withOtherSpan := base.Merge(otherSpan)
	if len(withOtherSpan.AreaReads) != 2 || withOtherSpan.CaptureWorkElapsed != 8*time.Millisecond {
		t.Fatalf("distinct spans of same file: areas=%d elapsed=%v, want 2 / 8ms",
			len(withOtherSpan.AreaReads), withOtherSpan.CaptureWorkElapsed)
	}

	// 2. Identical-content sibling files in the same directory are both preserved.
	sibling := SourceNavObservation{
		InvocationID:       "inv-area",
		CaptureWorkElapsed: 7 * time.Millisecond,
		AreaReads: []SourceNavAreaRead{{
			RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/b.go",
			Revision: "sha-same", FirstLine: 1, LastLine: 10, ObservedLines: 10,
		}},
	}
	withSibling := base.Merge(sibling)
	if len(withSibling.AreaReads) != 2 {
		t.Fatalf("identical-content sibling file: areas=%d, want 2", len(withSibling.AreaReads))
	}

	// 3. Genuine duplicate span is suppressed while preserving richer eligible metadata.
	richerDup := SourceNavObservation{
		InvocationID:       "inv-area",
		CaptureWorkElapsed: 9 * time.Millisecond,
		AreaReads: []SourceNavAreaRead{{
			RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/a.go",
			Revision: "sha-same", FirstLine: 1, LastLine: 10, ObservedLines: 10,
			CountsKnown: true, DirectFiles: 4, DirectDirs: 1,
			SampleNames:       []string{"a.go", "b.go"},
			NearestGuides:     []string{"pkg/AGENTS.md"},
			Language:          "go",
			DeclaredCallables: []string{"Run"},
		}},
	}
	deduped := base.Merge(richerDup)
	if len(deduped.AreaReads) != 1 {
		t.Fatalf("genuine duplicate span: areas=%d, want 1", len(deduped.AreaReads))
	}
	got := deduped.AreaReads[0]
	if !got.CountsKnown || got.DirectFiles != 4 || got.Language != "go" || len(got.SampleNames) != 2 || len(got.DeclaredCallables) != 1 {
		t.Fatalf("expected richer eligible metadata preserved on duplicate span, got %+v", got)
	}
}

// A second diagnostic may have identical fields but a different delivery
// contract. Preserve both through repeated merging in either order.
func TestInlineAdvisoryKeepsMatchingOrdinaryDiagnostic(t *testing.T) {
	code := policycode.GrepStoppedFiles
	details := map[string]any{"scope": "sample.go"}
	subject := &api.FeedbackSubject{Kind: "file", ID: "sample.go"}
	ordinary := ToolResultFacts{}.WithFeedback(code, details, subject)
	advisory := ToolResultFacts{}.WithInlineAdvisory(code, details, subject)
	for _, first := range []bool{true, false} {
		facts := ordinary.Merge(advisory)
		if first {
			facts = advisory.Merge(ordinary)
		}
		result := ComposeToolResult("out", facts.Merge(facts))
		if len(result.Codes) != 1 || len(result.Feedback) != 2 || result.Feedback[0].AdvisoryInlineOnly != first || result.Feedback[1].AdvisoryInlineOnly == first {
			t.Fatal("merge dropped or reclassified a same-code occurrence")
		}
		for _, item := range result.Feedback {
			item.Subject.ID = "changed"
			item.Details["scope"] = "changed"
		}
		for _, item := range facts.Feedback {
			if item.Subject.ID != subject.ID || item.Details["scope"] != details["scope"] {
				t.Fatal("composition mutated host facts")
			}
		}
	}
}

func TestPythonOutsidePathsAggregationAndSaturation(t *testing.T) {
	sample := func(p string) pythonruntime.OutsidePathSample {
		return pythonruntime.OutsidePathSample{Path: p, PathID: sha256.Sum256([]byte(p))}
	}
	first := &PythonOutsidePaths{
		Summary: &pythonruntime.OutsidePathSummary{
			Attempts: math.MaxInt32 - 1,
			Samples:  []pythonruntime.OutsidePathSample{sample("/a"), sample("/b")},
		},
		FolderVars: []string{"active", "sibling"},
	}
	second := &PythonOutsidePaths{
		Summary: &pythonruntime.OutsidePathSummary{
			Attempts: 10,
			Samples:  []pythonruntime.OutsidePathSample{sample("/b"), sample("/c")},
		},
		FolderVars: []string{"ignored"},
	}
	merged := ToolResultFacts{}.WithPythonOutsidePaths(first).Merge(ToolResultFacts{}.WithPythonOutsidePaths(second))
	if merged.PythonOutsidePaths.Empty() {
		t.Fatal("expected merged outside paths")
	}
	if merged.PythonOutsidePaths.Summary.Attempts != math.MaxInt32 {
		t.Fatalf("attempts = %d, want %d", merged.PythonOutsidePaths.Summary.Attempts, math.MaxInt32)
	}
	if len(merged.PythonOutsidePaths.Summary.Samples) != 3 ||
		merged.PythonOutsidePaths.Summary.Samples[0].Path != "/a" ||
		merged.PythonOutsidePaths.Summary.Samples[1].Path != "/b" ||
		merged.PythonOutsidePaths.Summary.Samples[2].Path != "/c" {
		t.Fatalf("unexpected merged samples: %+v", merged.PythonOutsidePaths.Summary.Samples)
	}
	if !reflect.DeepEqual(merged.PythonOutsidePaths.FolderVars, []string{"active", "sibling"}) {
		t.Fatalf("FolderVars = %v, want [active sibling]", merged.PythonOutsidePaths.FolderVars)
	}
}
