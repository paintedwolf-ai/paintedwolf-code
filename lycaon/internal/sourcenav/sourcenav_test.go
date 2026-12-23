package sourcenav_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	os.Exit(m.Run())
}

func warmGoGrammar(t *testing.T) {
	t.Helper()
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))
}

type stubManifests struct {
	manifest navcapture.CaptureManifest
	ok       bool
	onCall   func(ctx context.Context)
}

func (s stubManifests) SnapshotManifest(ctx context.Context, _, _ string) (navcapture.CaptureManifest, bool) {
	if s.onCall != nil {
		s.onCall(ctx)
	}
	return s.manifest, s.ok
}

type stubPublisher struct {
	mu      sync.Mutex
	pointer string
	ok      bool
	bodies  []string
}

func (p *stubPublisher) PublishReach(_ context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bodies = append(p.bodies, req.Body)
	if !p.ok {
		return sourcenav.PublishedReach{}
	}
	return sourcenav.PublishedReach{Path: p.pointer, Advance: func(_ context.Context, body string) bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.bodies = append(p.bodies, body)
		return true
	}}
}

// Foreground admission is held open for functional and interleaving tests.
// Exercise the actual expiry policy separately under controlled time.
func functionalService(captures *navcapture.CaptureIndex, manifests sourcenav.ManifestProvider, publisher sourcenav.ReachPublisher) *sourcenav.Service {
	return sourcenav.NewServiceWithForegroundDeadline(captures, manifests, publisher, func(ctx context.Context, _ time.Time) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	})
}

func evalAndCommit(t *testing.T, svc *sourcenav.Service, in sourcenav.EvaluateInput) (sourcenav.Note, bool) {
	t.Helper()
	svc.BeginTurn(in.SessionID, in.TurnID)
	p, ok := svc.Prepare(t.Context(), in)
	if !ok {
		return sourcenav.Note{}, false
	}
	svc.Settle(p, true, p.HasNote())
	return p.Note, p.HasNote()
}

func TestReadContextMissingNameAndMissingBoundary(t *testing.T) {
	warmGoGrammar(t)
	goSrc := strings.Join([]string{
		"package demo",
		"",
		"func Outer() {",
		"	x := 1",
		"	y := 2",
		"	z := x + y",
		"	_ = z",
		"}",
	}, "\n") + "\n"

	svc := functionalService(nil, nil, nil)

	// Mid-body slice missing name line -> missing_name variant within 25 ms default cap.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "demo.go",
				Revision:    "rev1",
				FirstLine:   5,
				LastLine:    7,
				SourceBytes: []byte(goSrc),
			}},
		},
	})
	if !ok {
		t.Fatal("expected SOURCE_READ_CONTEXT missing_name note")
	}
	if note.Policy != sourcenav.PolicyReadContext || note.Variant != sourcenav.VariantMissingName {
		t.Fatalf("got policy=%s variant=%s, want SOURCE_READ_CONTEXT/missing_name", note.Policy, note.Variant)
	}
	if note.UnitFirstLine != 3 || note.UnitLastLine != 8 || note.Path != "demo.go" {
		t.Fatalf("got unit %s:%d-%d, want demo.go:3-8", note.Path, note.UnitFirstLine, note.UnitLastLine)
	}
	if note.Summary == "" || len(note.Summary) > sourcenav.MaxNoteBytes {
		t.Fatalf("invalid summary length %d (max %d)", len(note.Summary), sourcenav.MaxNoteBytes)
	}

	// Distinct invocation in the SAME turn is deduplicated per unit across variants.
	if dup, dupOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "demo.go",
				Revision:    "rev1",
				FirstLine:   3,
				LastLine:    4,
				SourceBytes: []byte(goSrc),
			}},
		},
	}); dupOK {
		t.Fatalf("expected per-unit deduplication within same turn, got %+v", dup)
	}

	// Next turn (turn-2) evicts turn-1 state: opening read missing end -> missing_boundary.
	bNote, bOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-2",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-3",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "demo.go",
				Revision:    "rev1",
				FirstLine:   3,
				LastLine:    5,
				SourceBytes: []byte(goSrc),
			}},
		},
	})
	if !bOK || bNote.Variant != sourcenav.VariantMissingBoundary || bNote.UnitFirstLine != 3 || bNote.UnitLastLine != 8 {
		t.Fatalf("expected missing_boundary 3-8 on next turn, got ok=%v note=%+v", bOK, bNote)
	}

	// Complete unit yields no note (and does not climb to outer ancestor).
	if fullNote, fullOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-3",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-4",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "demo.go",
				Revision:    "rev1",
				FirstLine:   3,
				LastLine:    8,
				SourceBytes: []byte(goSrc),
			}},
		},
	}); fullOK {
		t.Fatalf("complete unit should not emit a note, got %+v", fullNote)
	}
}

func TestSuppressedDeliveryReleasesReservationForNextEligibleCall(t *testing.T) {
	warmGoGrammar(t)
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n}\n"
	svc := functionalService(nil, nil, nil)
	in := sourcenav.EvaluateInput{
		SessionID: "s-rel",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-a",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "demo.go",
				Revision:    "rev1",
				FirstLine:   4,
				LastLine:    5,
				SourceBytes: []byte(goSrc),
			}},
		},
	}
	svc.BeginTurn(in.SessionID, in.TurnID)
	p1, ok1 := svc.Prepare(t.Context(), in)
	if !ok1 || !p1.HasNote() {
		t.Fatal("expected first candidate")
	}
	// Simulate OAR suppression (e.g. higher-priority warning or render failure).
	svc.Settle(p1, true, false)

	// Next eligible delivery in the same turn must still be available.
	in.Observation.InvocationID = "inv-b"
	p2, ok2 := svc.Prepare(t.Context(), in)
	if !ok2 || !p2.HasNote() || p2.Note.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("suppressed candidate must not block next eligible delivery, got ok=%v note=%+v", ok2, p2.Note)
	}
	svc.Settle(p2, true, true)
}

func TestReadContextMarkdownSectionExtent(t *testing.T) {
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, fmt.Sprintf("preamble line %d", i))
	}
	lines = append(lines, "## Target Section") // line 51
	for i := 52; i <= 68; i++ {
		lines = append(lines, fmt.Sprintf("body line %d", i))
	}
	lines = append(lines, "## Next Peer") // line 69
	lines = append(lines, "peer body")
	mdSrc := strings.Join(lines, "\n") + "\n"

	svc := functionalService(nil, nil, nil)
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-md",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "docs/guide.md",
				Revision:    "md1",
				FirstLine:   51,
				LastLine:    57,
				SourceBytes: []byte(mdSrc),
			}},
		},
	})
	if !ok || note.Policy != sourcenav.PolicyReadContext || note.Variant != sourcenav.VariantMissingBoundary {
		t.Fatalf("expected markdown missing_boundary, got ok=%v note=%+v", ok, note)
	}
	if note.UnitFirstLine != 51 || note.UnitLastLine != 68 {
		t.Fatalf("got markdown extent %d-%d, want 51-68", note.UnitFirstLine, note.UnitLastLine)
	}
}

func TestWriteCalls63FileFixtureAndCommentOnlySuppression(t *testing.T) {
	warmGoGrammar(t)
	before := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	commentOnly := "package pkg\n\n// comment only\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	bodyEdit := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"

	files := make([]navcapture.PinnedFile, 0, 64)
	files = append(files, navcapture.PinnedFile{
		RootID:       "r1",
		Path:         "pkg/compute.go",
		OverlayBytes: []byte(bodyEdit),
	})
	for i := 1; i <= 63; i++ {
		callerSrc := fmt.Sprintf("package c%d\n\nfunc Use%d() int {\n\treturn Compute(%d)\n}\n", i, i, i)
		files = append(files, navcapture.PinnedFile{
			RootID:       "r1",
			Path:         fmt.Sprintf("callers/f%02d.go", i),
			OverlayBytes: []byte(callerSrc),
		})
	}
	manifest := navcapture.CaptureManifest{
		ScopeID:    "scope-1",
		ViewID:     "view-1",
		Revision:   1,
		Enumerated: true,
		Files:      files,
	}

	captures := navcapture.NewCaptureIndex(nil, nil, 256, 8<<20)
	// Warm captures through background preparation so foreground 25 ms query hits cached captures.
	prep := captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest:    manifest,
		Language:    "go",
		TargetNames: []string{"Compute"},
		Role:        navcapture.ReachRoleCall,
		Analyzer: func(ctx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
			out := repomap.TagsFromBytes(ctx, path, src)
			fc := navcapture.FileCapture{Language: out.Language}
			for _, d := range out.Definitions {
				fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{
					Kind: d.Kind, Name: d.Name, FirstLine: d.FirstLine, LastLine: d.LastLine, StartByte: d.StartByte, EndByte: d.EndByte,
				})
			}
			for _, c := range out.Calls {
				fc.Calls = append(fc.Calls, navcapture.CaptureCall{
					Name: c.Name, Line: c.Line, StartByte: c.StartByte, EndByte: c.EndByte,
				})
			}
			return fc, nil
		},
	})
	<-prep.Done()
	prep.Unsubscribe()

	pub := &stubPublisher{pointer: "@output/reach/r-123.txt", ok: true}
	svc := functionalService(captures, stubManifests{manifest: manifest, ok: true}, pub)

	// Comment-only edit produces 0 net changes -> suppressed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID:         "r1",
				ViewID:         "view-1",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev1",
				AfterRevision:  "rev2",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(commentOnly),
			}},
		},
	}); ok {
		t.Fatalf("comment-only edit must not emit write note, got %+v", note)
	}

	// Body edit across 63 matching files emits bounded write note + complete reach list within 25 ms.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID:         "r1",
				ViewID:         "view-1",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev1",
				AfterRevision:  "rev3",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(bodyEdit),
			}},
		},
	})
	if !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("expected SOURCE_WRITE_CALLS note, got ok=%v note=%+v", ok, note)
	}
	if note.DistinctSites != 63 || note.DistinctFiles != 63 || !note.CoverageComplete || note.Pointer != "@output/reach/r-123.txt" {
		t.Fatalf("got sites=%d files=%d complete=%v ptr=%q, want 63/63/true/@output/reach/r-123.txt",
			note.DistinctSites, note.DistinctFiles, note.CoverageComplete, note.Pointer)
	}
	if len(note.Summary) > sourcenav.MaxNoteBytes {
		t.Fatalf("write summary exceeded %d bytes: %d", sourcenav.MaxNoteBytes, len(note.Summary))
	}
	if len(pub.bodies) != 1 {
		t.Fatalf("expected 1 published reach list, got %d", len(pub.bodies))
	}
	for i := 1; i <= 63; i++ {
		wantPath := fmt.Sprintf("callers/f%02d.go:", i)
		if !strings.Contains(pub.bodies[0], wantPath) {
			t.Fatalf("published reach list missing caller %s", wantPath)
		}
	}
}

func TestWriteCallsRevisionContinuityWhitespaceAndMissingBytes(t *testing.T) {
	warmGoGrammar(t)
	v1 := "package pkg\nfunc Work(x int) int { return x + 1 }\n"
	v2 := "package pkg\nfunc Work(x int) int { return x + 2 }\n"
	v3 := "package pkg\nfunc Work(x int) int { return x + 3 }\n"
	caller := "package use\nfunc Run() { Work(1) }\n"

	manifest := navcapture.CaptureManifest{
		ScopeID:    "scope-rev",
		ViewID:     "view-1",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			{RootID: "r1", Path: "pkg/work.go", OverlayBytes: []byte(v3)},
			{RootID: "r1", Path: "pkg/ work.go", OverlayBytes: []byte(v3)},
			{RootID: "r1", Path: "use/use.go", OverlayBytes: []byte(caller)},
		},
	}
	captures := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
	svc := functionalService(captures, stubManifests{manifest: manifest, ok: true}, nil)

	// 1. Discontinuous revision gap (rev1->rev2 then rev-external->rev3) must be suppressed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev-external", AfterRevision: "rev3", BeforeBytes: []byte(v2), AfterBytes: []byte(v3)},
			},
		},
	}); ok {
		t.Fatalf("discontinuous write revision gap must be suppressed, got %+v", note)
	}

	// 2. Continuous repeated writes (rev1->rev2 then rev2->rev3) collapse cleanly.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev2", AfterRevision: "rev3", BeforeBytes: []byte(v2), AfterBytes: []byte(v3)},
			},
		},
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls || note.DistinctSites != 1 || note.DistinctFiles != 1 || !note.CoverageComplete {
		t.Fatalf("continuous writes should emit complete 1/1 SOURCE_WRITE_CALLS, got ok=%v note=%+v", ok, note)
	}

	// 3. Exact path identity including whitespace: "pkg/ work.go" is distinct from "pkg/work.go".
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t3",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/ work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
			},
		},
	}); !ok || note.Path != "pkg/ work.go" {
		t.Fatalf("whitespace path identity must be preserved, got ok=%v path=%q", ok, note.Path)
	}

	// 4. Missing before bytes (nil with BeforeAbsent=false) must NOT fabricate CallableCreated.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t4",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev0", AfterRevision: "rev1", BeforeBytes: nil, BeforeAbsent: false, AfterBytes: []byte(v1)},
			},
		},
	}); ok {
		t.Fatalf("missing bytes must be suppressed, got %+v", note)
	}

	// 5. Authorized empty before file (non-nil []byte{}) and pinned absent file (BeforeAbsent=true) both succeed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t5",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev0", AfterRevision: "rev1", BeforeBytes: []byte{}, AfterBytes: []byte(v1)},
			},
		},
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls || note.DistinctSites != 1 {
		t.Fatalf("authorized empty before file should detect CallableCreated, got ok=%v note=%+v", ok, note)
	}
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t6",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", AfterRevision: "rev1", BeforeAbsent: true, AfterBytes: []byte(v1)},
			},
		},
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls || note.DistinctSites != 1 {
		t.Fatalf("pinned absent->present creation should detect CallableCreated, got ok=%v note=%+v", ok, note)
	}
}

func TestForeground25msCapAndCancellationAcrossAllPolicies(t *testing.T) {
	warmGoGrammar(t)
	synctest.Test(t, checkForegroundExpiry)
}

func checkForegroundExpiry(t *testing.T) {
	v1 := "package pkg\nfunc Work(x int) int { return x + 1 }\n"
	v2 := "package pkg\nfunc Work(x int) int { return x + 2 }\n"
	caller := "package use\nfunc Run() { Work(1) }\n"

	// 1. Slow manifest provider with caller requesting 5 s MUST receive a clamped
	// <=25 ms ctx.Deadline(), observe cancellation, and leave no note, reservation,
	// or publication.
	var providerCalls atomic.Int32
	var deadlineViolations atomic.Int32
	var missingDeadlines atomic.Int32
	var observedCancels atomic.Int32
	slowManifests := stubManifests{
		manifest: navcapture.CaptureManifest{
			ScopeID: "scope-slow", ViewID: "v1", Revision: 1, Enumerated: true,
			Files: []navcapture.PinnedFile{
				{RootID: "r1", Path: "pkg/work.go", OverlayBytes: []byte(v2)},
				{RootID: "r1", Path: "use/use.go", OverlayBytes: []byte(caller)},
			},
		},
		ok: true,
		onCall: func(ctx context.Context) {
			providerCalls.Add(1)
			dl, hasDL := ctx.Deadline()
			if !hasDL {
				missingDeadlines.Add(1)
				return
			}
			if !dl.Equal(time.Now().Add(sourcenav.DefaultForegroundBudget)) {
				deadlineViolations.Add(1)
			}
			<-ctx.Done()
			if ctx.Err() == context.DeadlineExceeded {
				observedCancels.Add(1)
			}
		},
	}
	pub := &stubPublisher{pointer: "@output/reach/slow.txt", ok: true}
	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	svc := sourcenav.NewService(captures, slowManifests, pub)
	svc.BeginTurn("s-cap", "t1")

	pWrite, okWrite := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		SessionID:        "s-cap",
		TurnID:           "t1",
		CallerID:         "c1",
		ForegroundBudget: 5 * time.Second, // caller tries to exceed 25 ms ceiling
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID: "r1", ViewID: "v1", Path: "pkg/work.go",
				BeforeRevision: "r1", AfterRevision: "r2",
				BeforeBytes: []byte(v1), AfterBytes: []byte(v2),
			}},
		},
	})
	if okWrite && pWrite.HasNote() {
		t.Fatalf("expired write provider must not emit note: %+v", pWrite.Note)
	}
	if providerCalls.Load() != 1 || observedCancels.Load() != 1 {
		t.Fatalf("write provider calls=%d cancels=%d, want 1/1", providerCalls.Load(), observedCancels.Load())
	}
	if missingDeadlines.Load() != 0 || deadlineViolations.Load() != 0 {
		t.Fatalf("deadline violations: missing=%d over_budget=%d", missingDeadlines.Load(), deadlineViolations.Load())
	}
	if len(pub.bodies) != 0 {
		t.Fatalf("expired foreground write must not publish reach list, got %d", len(pub.bodies))
	}

	// Slow area provider also receives clamped <=25 ms deadline, observes cancellation,
	// and expires without claiming the first-area slot or publishing.
	areaIn := sourcenav.EvaluateInput{
		SessionID:        "s-cap",
		TurnID:           "t1",
		CallerID:         "c1",
		ForegroundBudget: 5 * time.Second,
		Observation: guidance.SourceNavObservation{
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID: "r1", ViewID: "v1", Dir: "pkg",
				ObservedLines: 10, DirectFiles: 2, Language: "go", DeclaredCallables: []string{"Work"},
			}},
		},
	}
	if pArea, okArea := svc.Prepare(t.Context(), areaIn); okArea && pArea.HasNote() {
		t.Fatalf("expired area provider must not emit note: %+v", pArea.Note)
	}
	if providerCalls.Load() != 2 || observedCancels.Load() != 2 {
		t.Fatalf("area provider calls=%d cancels=%d, want 2/2", providerCalls.Load(), observedCancels.Load())
	}
	if missingDeadlines.Load() != 0 || deadlineViolations.Load() != 0 {
		t.Fatalf("area deadline violations: missing=%d over_budget=%d", missingDeadlines.Load(), deadlineViolations.Load())
	}
	if len(pub.bodies) != 0 {
		t.Fatalf("expired foreground area must not publish reach list, got %d", len(pub.bodies))
	}

	// Verify expired area left no stale claim by issuing a fast area call for the same dir.
	fastSvc := sourcenav.NewService(nil, nil, nil)
	fastSvc.BeginTurn(areaIn.SessionID, areaIn.TurnID)
	if pFast, okFast := fastSvc.Prepare(t.Context(), areaIn); !okFast || !pFast.HasNote() {
		t.Fatalf("expected fast area note, got ok=%v note=%+v", okFast, pFast.Note)
	}
	// On the same svc, an area read without external reach (or with fast manifest) must still claim "pkg".
	noReachArea := areaIn
	noReachArea.Observation.AreaReads = []guidance.SourceNavAreaRead{{
		RootID: "r1", ViewID: "v1", Dir: "pkg",
		ObservedLines: 10, DirectFiles: 2,
	}}
	if pAfterExp, okAfterExp := svc.Prepare(t.Context(), noReachArea); !okAfterExp || !pAfterExp.HasNote() {
		t.Fatalf("expired area call left stale claim on svc: ok=%v note=%+v", okAfterExp, pAfterExp.Note)
	} else {
		svc.Settle(pAfterExp, true, true)
	}

	// 2. Pre-canceled context across all three policies emits no note and makes no claim,
	// while still allowing delivered source lines to settle cleanly.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	readIn := sourcenav.EvaluateInput{
		SessionID: "s-cancel",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "pkg/work.go", Revision: "r1",
				FirstLine: 2, LastLine: 2, SourceBytes: []byte("package pkg\nfunc Work() {\n\t_ = 1\n}\n"),
			}},
		},
	}
	pCancel, okCancel := svc.Prepare(canceledCtx, readIn)
	if okCancel && pCancel.HasNote() {
		t.Fatalf("canceled context must not emit read note: %+v", pCancel.Note)
	}
	// Next active call for the same unit still emits because canceled call made no claim.
	if fresh, ok := evalAndCommit(t, svc, readIn); !ok || fresh.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("canceled read must leave next eligible read available, got ok=%v note=%+v", ok, fresh)
	}
}

func TestParallelSettlementSerializesFirstAreaWithoutHoldingLockOnIO(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	manifests := stubManifests{
		manifest: navcapture.CaptureManifest{ScopeID: "s", ViewID: "v", Revision: 1, Enumerated: true},
		ok:       true,
		onCall: func(ctx context.Context) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		},
	}
	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	svc := functionalService(captures, manifests, nil)

	in := sourcenav.EvaluateInput{
		SessionID: "s-par",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID:            "r1",
				ViewID:            "v1",
				Dir:               "internal/pkg",
				ObservedLines:     10,
				DirectFiles:       4,
				Language:          "go",
				DeclaredCallables: []string{"Work"},
			}},
		},
	}

	svc.BeginTurn(in.SessionID, in.TurnID)
	var wg sync.WaitGroup
	var winners atomic.Int32
	wg.Add(2)
	go func() {
		defer wg.Done()
		if p, ok := svc.Prepare(t.Context(), in); ok {
			if p.HasNote() {
				winners.Add(1)
			}
			svc.Settle(p, true, p.HasNote())
		}
	}()
	<-started
	// While goroutine 1 is blocked inside SnapshotManifest, goroutine 2 MUST NOT
	// block on the service mutex and must complete Prepare/Settle cleanly.
	go func() {
		defer wg.Done()
		if p, ok := svc.Prepare(t.Context(), in); ok {
			if p.HasNote() {
				winners.Add(1)
			}
			svc.Settle(p, true, p.HasNote())
		}
		close(release)
	}()
	wg.Wait()

	if winners.Load() != 1 {
		t.Fatalf("parallel first-area claims must yield exactly 1 winner, got %d", winners.Load())
	}
}

func TestLateSettlementDoesNotEvictActiveTurnOrRepopulateClearedSession(t *testing.T) {
	warmGoGrammar(t)
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\tz := x + y\n\t_ = z\n}\n"
	svc := functionalService(nil, nil, nil)

	// 1. Prepare turn A (read + area), do not settle yet.
	readA := sourcenav.EvaluateInput{
		SessionID: "s-late",
		TurnID:    "turn-A",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-A",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 4, LastLine: 5, SourceBytes: []byte(goSrc),
			}},
		},
	}
	svc.BeginTurn("s-late", "turn-A")
	pendA, okA := svc.Prepare(t.Context(), readA)
	if !okA || !pendA.HasNote() {
		t.Fatalf("expected pending note for turn A, got ok=%v note=%+v", okA, pendA.Note)
	}

	areaA := sourcenav.EvaluateInput{
		SessionID: "s-late",
		TurnID:    "turn-A",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-A-area",
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID: "r1", ViewID: "v1", Dir: "internal/keep",
				ObservedLines: 10, DirectFiles: 3,
			}},
		},
	}
	pendAreaA, okAreaA := svc.Prepare(t.Context(), areaA)
	if !okAreaA || !pendAreaA.HasNote() {
		t.Fatalf("expected pending area note for turn A, got ok=%v", okAreaA)
	}

	// 2. Prepare and settle turn B in the same session.
	readB := readA
	readB.TurnID = "turn-B"
	readB.Observation.InvocationID = "inv-B1"
	svc.BeginTurn("s-late", "turn-B")
	pendB, okB := svc.Prepare(t.Context(), readB)
	if !okB || !pendB.HasNote() {
		t.Fatalf("expected pending note for turn B, got ok=%v", okB)
	}
	svc.Settle(pendB, true, true)

	// 3. Late settle turn A's read and area AFTER turn B is active.
	svc.Settle(pendA, true, true)
	svc.Settle(pendAreaA, true, true)

	// Turn B's read claim MUST still be intact (not evicted by turn A's late settlement).
	readB2 := readB
	readB2.Observation.InvocationID = "inv-B2"
	if dupB, dupOK := evalAndCommit(t, svc, readB2); dupOK {
		t.Fatalf("turn B read claim was evicted by turn A late settlement: got %+v", dupB)
	}

	// Session-wide area claim from turn A MUST be preserved in turn B (same session generation).
	areaB := areaA
	areaB.TurnID = "turn-B"
	areaB.Observation.InvocationID = "inv-B-area"
	if dupArea, dupOK := evalAndCommit(t, svc, areaB); dupOK {
		t.Fatalf("session-wide area claim from turn A must remain claimed in turn B: got %+v", dupArea)
	}

	// 4. Pending settlement after ClearSession MUST NOT repopulate closed session state.
	readC := readB
	readC.TurnID = "turn-C"
	readC.Observation.InvocationID = "inv-C"
	svc.BeginTurn("s-late", "turn-C")
	pendC, okC := svc.Prepare(t.Context(), readC)
	if !okC || !pendC.HasNote() {
		t.Fatalf("expected pending note for turn C, got ok=%v", okC)
	}
	svc.ClearSession("s-late")
	svc.Settle(pendC, true, true)

	if fresh, ok := evalAndCommit(t, svc, readC); !ok || fresh.Policy != sourcenav.PolicyReadContext {
		t.Fatalf("late settle after ClearSession repopulated closed read state: ok=%v note=%+v", ok, fresh)
	}
	if freshArea, ok := evalAndCommit(t, svc, areaA); !ok || freshArea.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("ClearSession must allow fresh area claim: ok=%v note=%+v", ok, freshArea)
	}

	// 5. Reopen with a live reservation: prepare area A -> ClearSession -> prepare
	// same area after reopening -> settle old A -> prepare third request before
	// new reservation settles. Stale settlement MUST NOT clear the live reservation!
	areaReopen := areaA
	areaReopen.SessionID = "s-reopen"
	svc.BeginTurn("s-reopen", areaReopen.TurnID)
	oldPend, okOld := svc.Prepare(t.Context(), areaReopen)
	if !okOld || !oldPend.HasNote() {
		t.Fatal("expected initial area reservation before ClearSession")
	}
	svc.ClearSession("s-reopen")

	svc.BeginTurn("s-reopen", areaReopen.TurnID)
	newPend, okNew := svc.Prepare(t.Context(), areaReopen)
	if !okNew || !newPend.HasNote() {
		t.Fatal("expected fresh area reservation after ClearSession reopen")
	}

	svc.Settle(oldPend, true, false)

	if thirdPend, okThird := svc.Prepare(t.Context(), areaReopen); okThird && thirdPend.HasNote() {
		t.Fatalf("stale settlement cleared live reopened reservation and allowed duplicate: %+v", thirdPend.Note)
	}

	svc.Settle(newPend, true, true)
	if afterCommit, okAfter := svc.Prepare(t.Context(), areaReopen); okAfter && afterCommit.HasNote() {
		t.Fatalf("committed reopened area claim must remain deduplicated: %+v", afterCommit.Note)
	}
}

func TestSettleDistinguishesSourceLineDeliveryFromNoteDelivery(t *testing.T) {
	warmGoGrammar(t)
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n}\n" // lines 3-6
	svc := functionalService(nil, nil, nil)

	firstHalf := sourcenav.EvaluateInput{
		SessionID: "s-dist",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 3, LastLine: 4, SourceBytes: []byte(goSrc),
			}},
		},
	}
	secondHalf := firstHalf
	secondHalf.Observation.InvocationID = "inv-2"
	secondHalf.Observation.Reads = []guidance.SourceNavReadWindow{{
		RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
		FirstLine: 5, LastLine: 6, SourceBytes: []byte(goSrc),
	}}

	// Case 1: Output was replaced (linesDelivered=false, noteDelivered=false).
	svc.BeginTurn(firstHalf.SessionID, firstHalf.TurnID)
	p1, ok1 := svc.Prepare(t.Context(), firstHalf)
	if !ok1 || !p1.HasNote() {
		t.Fatal("expected firstHalf candidate")
	}
	svc.Settle(p1, false, false)

	p2, ok2 := svc.Prepare(t.Context(), secondHalf)
	if !ok2 || !p2.HasNote() || p2.Note.Variant != sourcenav.VariantMissingName {
		t.Fatalf("replaced firstHalf must not record delivered lines: ok=%v note=%+v", ok2, p2.Note)
	}
	svc.Settle(p2, false, false)

	// Case 2: Source lines WERE delivered, but note was suppressed (linesDelivered=true, noteDelivered=false).
	p3, ok3 := svc.Prepare(t.Context(), firstHalf)
	if !ok3 || !p3.HasNote() {
		t.Fatal("expected firstHalf candidate after prior replaced output")
	}
	svc.Settle(p3, true, false)

	if p4, ok4 := svc.Prepare(t.Context(), secondHalf); ok4 && p4.HasNote() {
		t.Fatalf("delivered firstHalf + secondHalf covers full unit 3-6, must suppress note, got %+v", p4.Note)
	}
}

// Match the production publisher's ability to finish a cold lookup in the
// background rather than spending the foreground budget on eight misses.
type progressiveStub struct{ *stubPublisher }

func (p progressiveStub) CanProgressReach(context.Context, sourcenav.EvaluateInput) bool {
	return p.ok && p.pointer != ""
}

func TestClearSessionDuringLookupPreventsStaleBackgroundPreparation(t *testing.T) {
	warmGoGrammar(t)
	before := "package pkg\nfunc Compute(x int) int { return x + 1 }\n"
	after := "package pkg\nfunc Compute(x int) int { return x + 2 }\n"

	files := make([]navcapture.PinnedFile, 0, 12)
	files = append(files, navcapture.PinnedFile{RootID: "r1", Path: "pkg/compute.go", OverlayBytes: []byte(after)})
	for i := 1; i <= 11; i++ {
		src := fmt.Sprintf("package c%d\nfunc U%d() int { return Compute(%d) }\n", i, i, i)
		files = append(files, navcapture.PinnedFile{RootID: "r1", Path: fmt.Sprintf("callers/f%02d.go", i), OverlayBytes: []byte(src)})
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	prepareDone := make(chan struct{})
	var blockedOnce atomic.Bool
	var releasedBeforeTimeout atomic.Bool
	manifests := stubManifests{
		manifest: navcapture.CaptureManifest{
			ScopeID: "scope-bg", RootID: "r1", ViewID: "primary", Revision: 1, Enumerated: true, Files: files,
		},
		ok: true,
		onCall: func(ctx context.Context) {
			if blockedOnce.CompareAndSwap(false, true) {
				close(entered)
				select {
				case <-release:
					if ctx.Err() == nil {
						releasedBeforeTimeout.Store(true)
					}
				case <-ctx.Done():
				}
			}
		},
	}

	captures := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
	pub := progressiveStub{&stubPublisher{ok: true, pointer: "@output/reach/test.txt"}}
	svc := functionalService(captures, manifests, pub)

	writeIn := sourcenav.EvaluateInput{
		SessionID: "s-bg",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID: "r1", ViewID: "primary", Path: "pkg/compute.go",
				BeforeRevision: "r1", AfterRevision: "r2",
				BeforeBytes: []byte(before), AfterBytes: []byte(after),
			}},
		},
	}

	svc.BeginTurn("s-bg", writeIn.TurnID)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(prepareDone)
		p, ok := svc.Prepare(t.Context(), writeIn)
		if ok {
			svc.Settle(p, true, p.HasNote())
		}
	}()

	select {
	case <-entered:
	case <-prepareDone:
		t.Fatal("Prepare exited before reaching manifest provider")
	}
	// Clear the session while the first lookup is in flight, AND recreate the same
	// session ID with a read observation so a newer sessionGen is active.
	svc.ClearSession("s-bg")
	svc.BeginTurn("s-bg", "t-reopen")
	reopenIn := sourcenav.EvaluateInput{
		SessionID: "s-bg",
		TurnID:    "t-reopen",
		CallerID:  "c1",
		Observation: guidance.SourceNavObservation{
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "primary", Path: "pkg/compute.go", Revision: "r2",
				FirstLine: 2, LastLine: 2, SourceBytes: []byte(after),
			}},
		},
	}
	if rp, rok := svc.Prepare(t.Context(), reopenIn); rok {
		svc.Settle(rp, true, rp.HasNote())
	}

	// Release the stale in-flight lookup: it MUST NOT install a background build
	// into the cleared/reopened session.
	close(release)
	wg.Wait()

	if !releasedBeforeTimeout.Load() {
		t.Fatal("provider timed out before release; ordering race was not exercised")
	}
	if st := captures.Stats(); st.BackgroundBuilds != 0 || st.ActiveBuildBytes != 0 {
		t.Fatalf("stale lookup after ClearSession+reopen installed background build: stats=%+v", st)
	}

	// Positive admission control: clear the test capture cache so the scope is
	// demonstrably cold (>8 misses), assert the foreground lookup is partial,
	// and verify background preparation is admitted and completes.
	captures.InvalidateScope("scope-bg")
	writeIn.TurnID = "t-active"
	svc.BeginTurn("s-bg", "t-active")
	if ap, aok := svc.Prepare(t.Context(), writeIn); !aok || !ap.HasNote() {
		t.Fatalf("positive control write failed on active session: ok=%v note=%+v", aok, ap.Note)
	} else {
		if ap.Note.CoverageComplete {
			t.Fatalf("expected cold positive control lookup to be partial before background admission, got %+v", ap.Note)
		}
		svc.Settle(ap, true, true)
	}
	testutil.WaitFor(t, "positive control background selection", func() bool {
		st := captures.Stats()
		return st.BackgroundBuilds >= 1 && st.ActiveBuildBytes == 0 && st.Entries > 0
	})

	svc.ClearSession("s-bg")
}

func TestAreaContextAggregationDeduplicatesOverlappingWindowsAndTruncatedCounts(t *testing.T) {
	svc := functionalService(nil, nil, nil)
	svc.BeginTurn("s-agg", "t1")

	// pkgA has two overlapping reads (1..20 and 10..25 => 25 distinct lines, NOT 36).
	// pkgB has one read (1..30 => 30 distinct lines) with CountsTruncated=true.
	// True distinct-line aggregation MUST pick pkgB and format truncated counts with "+".
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s-agg",
		TurnID:    "t1",
		CallerID:  "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-agg",
			TurnID:       "t1",
			CallerID:     "coordinator",
			AreaReads: []guidance.SourceNavAreaRead{
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgA", Path: "pkgA/a.go", Revision: "rev1",
					FirstLine: 1, LastLine: 20, ObservedLines: 20, DirectFiles: 3, DirectDirs: 1,
				},
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgA", Path: "pkgA/a.go", Revision: "rev1",
					FirstLine: 10, LastLine: 25, ObservedLines: 16, DirectFiles: 3, DirectDirs: 1,
				},
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgB", Path: "pkgB/b.go", Revision: "rev2",
					FirstLine: 1, LastLine: 30, ObservedLines: 30, DirectFiles: 256, DirectDirs: 2,
					CountsTruncated: true,
				},
			},
		},
	})
	if !ok || !cand.HasNote() {
		t.Fatalf("expected area note, got ok=%v cand=%+v", ok, cand)
	}
	if cand.Note.Path != "pkgB" {
		t.Fatalf("expected pkgB (30 distinct lines) to beat overlapping pkgA (25 distinct lines), got %q", cand.Note.Path)
	}
	if !strings.Contains(cand.Note.Summary, "256+") {
		t.Fatalf("expected truncated count marker 256+ in summary, got %q", cand.Note.Summary)
	}
	svc.Settle(cand, true, true)
}

func TestPendingNoteHasNoteRequiresNonblankSummary(t *testing.T) {
	t.Parallel()

	for _, policy := range []string{sourcenav.PolicyAreaContext, sourcenav.PolicyReadContext, sourcenav.PolicyWriteCalls} {
		empty := sourcenav.PendingNote{Note: sourcenav.Note{Policy: policy, Summary: ""}}
		if empty.HasNote() {
			t.Fatalf("%s with empty summary must report HasNote()=false", policy)
		}
		whitespace := sourcenav.PendingNote{Note: sourcenav.Note{Policy: policy, Summary: "   \t\n"}}
		if whitespace.HasNote() {
			t.Fatalf("%s with whitespace summary must report HasNote()=false", policy)
		}
		valid := sourcenav.PendingNote{Note: sourcenav.Note{Policy: policy, Summary: "valid note"}}
		if !valid.HasNote() {
			t.Fatalf("%s with nonblank summary must report HasNote()=true", policy)
		}
	}
}

type hookReachPublisher struct {
	fn func(ctx context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach
}

func (p hookReachPublisher) PublishReach(ctx context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	if p.fn == nil {
		return sourcenav.PublishedReach{}
	}
	return p.fn(ctx, req)
}

type reachPolicy struct {
	name string
	want string
	obs  guidance.SourceNavObservation
}

func TestReachPublicationExpiryPreservesCommittedPointerAndSuppressesUnpublished(t *testing.T) {
	t.Parallel()
	warmGoGrammar(t)

	callerSrc := []byte("package caller\nfunc Use() { Alpha(1) }\n")
	callerSrc2 := []byte("package caller\nfunc Use2() { Alpha(2) }\n")
	manifest := navcapture.CaptureManifest{
		ScopeID:    "proj-exp",
		RootID:     "r1",
		RootPath:   "/repo",
		ViewID:     "primary",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			{
				RootID: "r1", Path: "caller/use.go", Size: int64(len(callerSrc)),
				OverlayBytes: callerSrc,
			},
			{
				RootID: "r1", Path: "caller/use2.go", Size: int64(len(callerSrc2)),
				OverlayBytes: callerSrc2,
			},
		},
	}
	areaObs := guidance.SourceNavObservation{
		AreaReads: []guidance.SourceNavAreaRead{{
			RootID: "r1", ViewID: "primary", Dir: "pkg", Path: "pkg/target.go", Revision: "rev1",
			FirstLine: 1, LastLine: 2, ObservedLines: 2, DirectFiles: 1, CountsKnown: true,
			Language: "go", DeclaredCallables: []string{"Alpha"},
		}},
	}
	writeObs := guidance.SourceNavObservation{
		Writes: []guidance.SourceNavCommittedWrite{{
			RootID: "r1", ViewID: "primary", Path: "pkg/target.go",
			BeforeRevision: "rev1", AfterRevision: "rev2",
			BeforeBytes: []byte("package pkg\nfunc Alpha() int { return 1 }\n"),
			AfterBytes:  []byte("package pkg\nfunc Alpha(n int) int { return n }\n"),
		}},
	}

	policies := []reachPolicy{
		{name: "area_context", want: sourcenav.PolicyAreaContext, obs: areaObs},
		{name: "write_calls", want: sourcenav.PolicyWriteCalls, obs: writeObs},
	}

	for _, pol := range policies {
		t.Run(pol.name, func(t *testing.T) {
			t.Parallel()

			checkLateReachWithdrawn(t, manifest, pol)
			checkCommittedReachPointer(t, manifest, pol)
			checkDeclinedReachHasNoPointer(t, manifest, pol)
			checkExpiredBudgetSkipsReach(t, manifest, pol)
			checkCanceledTurnWithdrawsReach(t, manifest, pol)
			checkInvalidatedScopeWithdrawsReach(t, manifest, pol)
		})
	}
}

// checkLateReachWithdrawn: Late worker past evalCtx deadline: stageReach does NOT wait past the
// evaluation budget, emits no false @output/reach/ link, and withdraws the
// unclaimed view exactly once when the late worker finishes.
func checkLateReachWithdrawn(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		manifests := stubManifests{manifest: manifest, ok: true}
		var withdraws atomic.Int32
		pub := hookReachPublisher{fn: func(ctx context.Context, _ sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			time.Sleep(sourcenav.DefaultForegroundBudget + 5*time.Millisecond)
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("expected real foreground deadline expiry, got %v", ctx.Err())
			}
			return sourcenav.PublishedReach{
				Path:     "@output/reach/late-unclaimed.txt",
				Withdraw: func() { withdraws.Add(1) },
			}
		}}
		svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 16, 1<<20), manifests, pub)
		svc.BeginTurn("s-late", "t1")
		start := time.Now()
		p, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
			SessionID: "s-late", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if elapsed := time.Since(start); elapsed > sourcenav.DefaultForegroundBudget+time.Millisecond {
			t.Fatalf("Prepare waited past eval budget for late publisher: elapsed=%v", elapsed)
		}
		if ok && p.HasNote() && (p.Note.Pointer != "" || strings.Contains(p.Note.Summary, "@output/reach/")) {
			t.Fatalf("late publisher leaked false pointer: pointer=%q summary=%q", p.Note.Pointer, p.Note.Summary)
		}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		if got := withdraws.Load(); got != 1 {
			t.Fatalf("unclaimed late publication withdrew %d times, want exactly 1", got)
		}
	})
}

// checkCommittedReachPointer: Completed handoff within budget preserves pointer; unclaimed settlement
// withdraws exactly once, while claimed delivery preserves the view.
func checkCommittedReachPointer(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		manifests := stubManifests{manifest: manifest, ok: true}
		var pubCalls atomic.Int32
		var withdraws atomic.Int32
		pub := hookReachPublisher{fn: func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			pubCalls.Add(1)
			return sourcenav.PublishedReach{
				Path:     "@output/reach/committed.txt",
				Withdraw: func() { withdraws.Add(1) },
			}
		}}
		svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 16, 1<<20), manifests, pub)
		svc.BeginTurn("s-ok", "t1")
		p, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
			SessionID: "s-ok", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if !ok || !p.HasNote() || p.Note.Policy != pol.want {
			t.Fatalf("got ok=%v note=%+v pubCalls=%d withdraws=%d, want policy %s", ok, p.Note, pubCalls.Load(), withdraws.Load(), pol.want)
		}
		if p.Note.Pointer != "@output/reach/committed.txt" || !strings.Contains(p.Note.Summary, "@output/reach/committed.txt") {
			t.Fatalf("committed publication missing pointer: pointer=%q summary=%q", p.Note.Pointer, p.Note.Summary)
		}
		svc.Settle(p, true, false)
		synctest.Wait()
		if got := withdraws.Load(); got != 1 {
			t.Fatalf("unclaimed settled publication withdrew %d times, want exactly 1", got)
		}
		// Re-settling or clearing session must not double-withdraw.
		svc.Settle(p, true, false)
		svc.ClearSession("s-ok")
		synctest.Wait()
		if got := withdraws.Load(); got != 1 {
			t.Fatalf("duplicate settle/clear caused %d withdrawals, want 1", got)
		}
	})
}

// checkDeclinedReachHasNoPointer: PublishReach declines (screening/storage/publish failure):
// note still renders without any false @output/reach/ link.
func checkDeclinedReachHasNoPointer(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		manifests := stubManifests{manifest: manifest, ok: true}
		declinePub := hookReachPublisher{fn: func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			return sourcenav.PublishedReach{}
		}}
		svcDecline := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 16, 1<<20), manifests, declinePub)
		svcDecline.BeginTurn("s2", "t1")
		pDec, okDec := svcDecline.Prepare(t.Context(), sourcenav.EvaluateInput{
			SessionID: "s2", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if !okDec || !pDec.HasNote() || pDec.Note.Policy != pol.want {
			t.Fatalf("declined publish got ok=%v note=%+v, want policy %s", okDec, pDec.Note, pol.want)
		}
		if pDec.Note.Pointer != "" || strings.Contains(pDec.Note.Summary, "@output/reach/") {
			t.Fatalf("declined publish leaked false pointer: pointer=%q summary=%q", pDec.Note.Pointer, pDec.Note.Summary)
		}
	})
}

// checkExpiredBudgetSkipsReach: Real 25 ms evalCtx expires BEFORE PublishReach is called:
// PublishReach is not called and no false @output/reach/ link is emitted.
func checkExpiredBudgetSkipsReach(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var publishCalls atomic.Int32
		slowManifest := manifest
		slowManifest.Files = []navcapture.PinnedFile{{
			RootID: "r1", Path: "caller/use.go", Size: manifest.Files[0].Size, ContentDigest: "d-caller-slow",
			ReadBytes: func(ctx context.Context) ([]byte, error) {
				time.Sleep(sourcenav.DefaultForegroundBudget + time.Millisecond)
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Errorf("expected real foreground deadline expiry in ReadBytes, got %v", ctx.Err())
				}
				return manifest.Files[0].OverlayBytes, nil
			},
		}}
		pub := hookReachPublisher{fn: func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			publishCalls.Add(1)
			return sourcenav.PublishedReach{Path: "@output/reach/should-not-publish.txt"}
		}}
		svc := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 16, 1<<20), stubManifests{manifest: slowManifest, ok: true}, pub)
		svc.BeginTurn("s-preexp", "t1")
		defer func() {
			svc.ClearSession("s-preexp")
			synctest.Wait()
		}()
		pExp, okExp := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
			SessionID: "s-preexp", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if publishCalls.Load() != 0 {
			t.Fatalf("PublishReach called %d times after evalCtx expiry, want 0", publishCalls.Load())
		}
		if okExp && pExp.HasNote() && (pExp.Note.Pointer != "" || strings.Contains(pExp.Note.Summary, "@output/reach/")) {
			t.Fatalf("expired pre-publish emitted false pointer: pointer=%q summary=%q", pExp.Note.Pointer, pExp.Note.Summary)
		}
	})
}

// checkCanceledTurnWithdrawsReach: parentCtx canceled during PublishReach: note is suppressed cleanly and
// view is withdrawn exactly once.
func checkCanceledTurnWithdrawsReach(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		manifests := stubManifests{manifest: manifest, ok: true}
		var withdraws atomic.Int32
		parentCtx, cancelParent := context.WithCancel(t.Context())
		cancelParentPub := hookReachPublisher{fn: func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			cancelParent()
			return sourcenav.PublishedReach{
				Path:     "@output/reach/canceled.txt",
				Withdraw: func() { withdraws.Add(1) },
			}
		}}
		svcCanceled := sourcenav.NewService(navcapture.NewCaptureIndex(nil, nil, 16, 1<<20), manifests, cancelParentPub)
		svcCanceled.BeginTurn("s3", "t1")
		pCan, okCan := svcCanceled.Prepare(parentCtx, sourcenav.EvaluateInput{
			SessionID: "s3", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if okCan && pCan.HasNote() {
			t.Fatalf("canceled parentCtx must suppress note, got %+v", pCan.Note)
		}
		synctest.Wait()
		if got := withdraws.Load(); got != 1 {
			t.Fatalf("canceled publication withdrew %d times, want exactly 1", got)
		}
	})
}

// checkInvalidatedScopeWithdrawsReach: Scope invalidated during PublishReach: note is suppressed cleanly and
// view is withdrawn exactly once.
func checkInvalidatedScopeWithdrawsReach(t *testing.T, manifest navcapture.CaptureManifest, pol reachPolicy) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		manifests := stubManifests{manifest: manifest, ok: true}
		var withdraws atomic.Int32
		captures := navcapture.NewCaptureIndex(nil, nil, 16, 1<<20)
		invPub := hookReachPublisher{fn: func(context.Context, sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
			captures.InvalidateScope("proj-exp")
			return sourcenav.PublishedReach{
				Path:     "@output/reach/invalidated.txt",
				Withdraw: func() { withdraws.Add(1) },
			}
		}}
		svcInv := sourcenav.NewService(captures, manifests, invPub)
		svcInv.BeginTurn("s4", "t1")
		pInv, okInv := svcInv.Prepare(t.Context(), sourcenav.EvaluateInput{
			SessionID: "s4", ProjectID: "proj-exp", SessionOutputDir: "/out",
			TurnID: "t1", CallerID: "c1", Observation: pol.obs,
		})
		if okInv && pInv.HasNote() {
			t.Fatalf("invalidated scope must suppress note, got %+v", pInv.Note)
		}
		synctest.Wait()
		if got := withdraws.Load(); got != 1 {
			t.Fatalf("invalidated publication withdrew %d times, want exactly 1", got)
		}
	})
}
