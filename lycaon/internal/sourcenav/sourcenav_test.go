package sourcenav_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

type stubManifests struct {
	manifest navcapture.CaptureManifest
	ok       bool
	onCall   func()
}

func (s stubManifests) SnapshotManifest(context.Context, string, string) (navcapture.CaptureManifest, bool) {
	if s.onCall != nil {
		s.onCall()
	}
	return s.manifest, s.ok
}

type stubPublisher struct {
	mu      sync.Mutex
	pointer string
	ok      bool
	bodies  []string
}

func (p *stubPublisher) PublishReach(_ context.Context, req sourcenav.ReachPublishRequest) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bodies = append(p.bodies, req.Body)
	return p.pointer, p.ok
}

func evalAndCommit(t *testing.T, svc *sourcenav.Service, in sourcenav.EvaluateInput) (sourcenav.Note, bool) {
	t.Helper()
	p, ok := svc.Prepare(t.Context(), in)
	if !ok {
		return sourcenav.Note{}, false
	}
	svc.Settle(p, true, p.HasNote())
	return p.Note, p.HasNote()
}

func TestReadContextMissingNameAndMissingBoundary(t *testing.T) {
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

	svc := sourcenav.NewService(nil, nil, nil)

	// Mid-body slice missing name line -> missing_name variant.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-1",
			Reads: []sourcenav.ReadWindow{{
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
	if !strings.Contains(note.Summary, "Outer") || !strings.Contains(note.Summary, "3-8") {
		t.Fatalf("summary %q missing Outer or 3-8", note.Summary)
	}
	if len(note.Summary) > sourcenav.MaxNoteBytes {
		t.Fatalf("summary exceeded %d bytes: %d", sourcenav.MaxNoteBytes, len(note.Summary))
	}

	// Distinct invocation in the SAME turn is deduplicated per unit across variants.
	if dup, dupOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-2",
			Reads: []sourcenav.ReadWindow{{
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
		Observation: sourcenav.Observation{
			InvocationID: "inv-3",
			Reads: []sourcenav.ReadWindow{{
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
	if !bOK || bNote.Variant != sourcenav.VariantMissingBoundary {
		t.Fatalf("expected missing_boundary note on next turn, got ok=%v note=%+v", bOK, bNote)
	}
	if !strings.Contains(bNote.Summary, "3-8") {
		t.Fatalf("missing_boundary summary %q missing extent 3-8", bNote.Summary)
	}

	// Complete unit yields no note (and does not climb to outer ancestor).
	if fullNote, fullOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "turn-3",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-4",
			Reads: []sourcenav.ReadWindow{{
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
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n}\n"
	svc := sourcenav.NewService(nil, nil, nil)
	in := sourcenav.EvaluateInput{
		SessionID: "s-rel",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-a",
			Reads: []sourcenav.ReadWindow{{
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
	p1, ok1 := svc.Prepare(t.Context(), in)
	if !ok1 {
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

	svc := sourcenav.NewService(nil, nil, nil)
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-md",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Reads: []sourcenav.ReadWindow{{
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
	if !strings.Contains(note.Summary, "51-68") {
		t.Fatalf("expected markdown extent 51-68 in %q", note.Summary)
	}
}

func TestWriteCalls63FileFixtureAndCommentOnlySuppression(t *testing.T) {
	before := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	commentOnly := "package pkg\n\n// comment only\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	bodyEdit := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"

	files := make([]navcapture.PinnedFile, 0, 64)
	files = append(files, navcapture.PinnedFile{
		RootID:        "r1",
		Path:          "pkg/compute.go",
		ContentDigest: "edited",
		OverlayBytes:  []byte(bodyEdit),
	})
	for i := 1; i <= 63; i++ {
		callerSrc := fmt.Sprintf("package c%d\n\nfunc Use%d() int {\n\treturn Compute(%d)\n}\n", i, i, i)
		files = append(files, navcapture.PinnedFile{
			RootID:        "r1",
			Path:          fmt.Sprintf("callers/f%02d.go", i),
			ContentDigest: fmt.Sprintf("d%02d", i),
			OverlayBytes:  []byte(callerSrc),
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
	pub := &stubPublisher{pointer: "@output/reach/r-123.txt", ok: true}
	svc := sourcenav.NewService(captures, stubManifests{manifest: manifest, ok: true}, pub)

	// Comment-only edit produces 0 net changes -> suppressed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{{
				RootID:         "r1",
				ViewID:         "view-1",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev1",
				AfterRevision:  "rev2",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(commentOnly),
			}},
		},
		ForegroundBudget: 5 * time.Second,
	}); ok {
		t.Fatalf("comment-only edit must not emit write note, got %+v", note)
	}

	// Body edit across 63 matching files emits bounded write note + progressive list.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{{
				RootID:         "r1",
				ViewID:         "view-1",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev1",
				AfterRevision:  "rev3",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(bodyEdit),
			}},
		},
		ForegroundBudget: 5 * time.Second,
	})
	if !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("expected SOURCE_WRITE_CALLS note, got ok=%v note=%+v", ok, note)
	}
	if !strings.Contains(note.Summary, "63 sites in 63 files") || !strings.Contains(note.Summary, "@output/reach/r-123.txt") {
		t.Fatalf("unexpected write summary: %q", note.Summary)
	}
	if len(note.Summary) > sourcenav.MaxNoteBytes {
		t.Fatalf("write summary exceeded %d bytes: %d", sourcenav.MaxNoteBytes, len(note.Summary))
	}
	if len(pub.bodies) != 1 || !strings.Contains(pub.bodies[0], "matches: files=63 sites=63") {
		t.Fatalf("unexpected published reach body: %v", pub.bodies)
	}
}

func TestWriteCallsRevisionContinuityWhitespaceAndMissingBytes(t *testing.T) {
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
			{RootID: "r1", Path: "pkg/work.go", ContentDigest: "w3", OverlayBytes: []byte(v3)},
			{RootID: "r1", Path: "pkg/ work.go", ContentDigest: "ws3", OverlayBytes: []byte(v3)},
			{RootID: "r1", Path: "use/use.go", ContentDigest: "u1", OverlayBytes: []byte(caller)},
		},
	}
	captures := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
	svc := sourcenav.NewService(captures, stubManifests{manifest: manifest, ok: true}, nil)

	// 1. Discontinuous revision gap (rev1->rev2 then rev-external->rev3) must be suppressed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev-external", AfterRevision: "rev3", BeforeBytes: []byte(v2), AfterBytes: []byte(v3)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); ok {
		t.Fatalf("discontinuous write revision gap must be suppressed, got %+v", note)
	}

	// 2. Continuous repeated writes (rev1->rev2 then rev2->rev3) collapse cleanly.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev2", AfterRevision: "rev3", BeforeBytes: []byte(v2), AfterBytes: []byte(v3)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("continuous writes should emit SOURCE_WRITE_CALLS, got ok=%v note=%+v", ok, note)
	}

	// 3. Exact path identity including whitespace: "pkg/ work.go" is distinct from "pkg/work.go".
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t3",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/ work.go", BeforeRevision: "rev1", AfterRevision: "rev2", BeforeBytes: []byte(v1), AfterBytes: []byte(v2)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); !ok || note.Path != "pkg/ work.go" {
		t.Fatalf("whitespace path identity must be preserved, got ok=%v path=%q", ok, note.Path)
	}

	// 4. Missing before bytes (nil with BeforeAbsent=false) must NOT fabricate CallableCreated.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t4",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev0", AfterRevision: "rev1", BeforeBytes: nil, BeforeAbsent: false, AfterBytes: []byte(v1)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); ok {
		t.Fatalf("missing bytes must be suppressed, got %+v", note)
	}

	// 5. Authorized empty before file (non-nil []byte{}) and pinned absent file (BeforeAbsent=true) both succeed.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t5",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", BeforeRevision: "rev0", AfterRevision: "rev1", BeforeBytes: []byte{}, AfterBytes: []byte(v1)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("authorized empty before file should detect CallableCreated, got ok=%v note=%+v", ok, note)
	}
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		SessionID: "s-rev",
		TurnID:    "t6",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{
				{RootID: "r1", ViewID: "view-1", Path: "pkg/work.go", AfterRevision: "rev1", BeforeAbsent: true, AfterBytes: []byte(v1)},
			},
		},
		ForegroundBudget: 2 * time.Second,
	}); !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("pinned absent->present creation should detect CallableCreated, got ok=%v note=%+v", ok, note)
	}
}

func TestParallelSettlementSerializesFirstAreaWithoutHoldingLockOnIO(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	manifests := stubManifests{
		manifest: navcapture.CaptureManifest{ScopeID: "s", ViewID: "v", Revision: 1, Enumerated: true},
		ok:       true,
		onCall: func() {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-release
			}
		},
	}
	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	svc := sourcenav.NewService(captures, manifests, nil)

	in := sourcenav.EvaluateInput{
		SessionID: "s-par",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			AreaReads: []sourcenav.AreaRead{{
				RootID:            "r1",
				ViewID:            "v1",
				Dir:               "internal/pkg",
				ObservedLines:     10,
				DirectFiles:       4,
				Language:          "go",
				DeclaredCallables: []string{"Work"},
			}},
		},
		ForegroundBudget: 2 * time.Second,
	}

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
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\tz := x + y\n\t_ = z\n}\n"
	svc := sourcenav.NewService(nil, nil, nil)

	// 1. Prepare turn A (read + area), do not settle yet.
	readA := sourcenav.EvaluateInput{
		SessionID: "s-late",
		TurnID:    "turn-A",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-A",
			Reads: []sourcenav.ReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 4, LastLine: 5, SourceBytes: []byte(goSrc),
			}},
		},
	}
	pendA, okA := svc.Prepare(t.Context(), readA)
	if !okA || !pendA.HasNote() {
		t.Fatalf("expected pending note for turn A, got ok=%v note=%+v", okA, pendA.Note)
	}

	// Also prepare an area note in turn A (session-wide claim).
	areaA := sourcenav.EvaluateInput{
		SessionID: "s-late",
		TurnID:    "turn-A",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-A-area",
			AreaReads: []sourcenav.AreaRead{{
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

	// Session-wide area claim from turn A MUST be preserved in turn B (same session epoch).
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
	pendC, okC := svc.Prepare(t.Context(), readC)
	if !okC || !pendC.HasNote() {
		t.Fatalf("expected pending note for turn C, got ok=%v", okC)
	}
	svc.ClearSession("s-late")
	svc.Settle(pendC, true, true)

	// Reopening the same session ID and turn C must NOT see stale state from pendC.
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
	oldPend, okOld := svc.Prepare(t.Context(), areaReopen)
	if !okOld || !oldPend.HasNote() {
		t.Fatal("expected initial area reservation before ClearSession")
	}
	svc.ClearSession("s-reopen")

	newPend, okNew := svc.Prepare(t.Context(), areaReopen)
	if !okNew || !newPend.HasNote() {
		t.Fatal("expected fresh area reservation after ClearSession reopen")
	}

	// Stale settle of oldPend must NOT remove newPend's live reservation!
	svc.Settle(oldPend, true, false)

	if thirdPend, okThird := svc.Prepare(t.Context(), areaReopen); okThird && thirdPend.HasNote() {
		t.Fatalf("stale settlement cleared live reopened reservation and allowed duplicate: %+v", thirdPend.Note)
	}

	// Settling newPend with noteDelivered=true commits the single winner cleanly.
	svc.Settle(newPend, true, true)
	if afterCommit, okAfter := svc.Prepare(t.Context(), areaReopen); okAfter && afterCommit.HasNote() {
		t.Fatalf("committed reopened area claim must remain deduplicated: %+v", afterCommit.Note)
	}
}

func TestSettleDistinguishesSourceLineDeliveryFromNoteDelivery(t *testing.T) {
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n}\n" // lines 3-6
	svc := sourcenav.NewService(nil, nil, nil)

	firstHalf := sourcenav.EvaluateInput{
		SessionID: "s-dist",
		TurnID:    "turn-1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			InvocationID: "inv-1",
			Reads: []sourcenav.ReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 3, LastLine: 4, SourceBytes: []byte(goSrc),
			}},
		},
	}
	secondHalf := firstHalf
	secondHalf.Observation.InvocationID = "inv-2"
	secondHalf.Observation.Reads = []sourcenav.ReadWindow{{
		RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
		FirstLine: 5, LastLine: 6, SourceBytes: []byte(goSrc),
	}}

	// Case 1: Output was replaced (linesDelivered=false, noteDelivered=false).
	// Lines 3-4 were NOT delivered, so reading 5-6 still sees missing_name!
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
	// Reading 5-6 now completes the union [3..6] -> unit is fully covered, so NO note is emitted!
	p3, ok3 := svc.Prepare(t.Context(), firstHalf)
	if !ok3 || !p3.HasNote() {
		t.Fatal("expected firstHalf candidate after prior replaced output")
	}
	svc.Settle(p3, true, false)

	if p4, ok4 := svc.Prepare(t.Context(), secondHalf); ok4 && p4.HasNote() {
		t.Fatalf("delivered firstHalf + secondHalf covers full unit 3-6, must suppress note, got %+v", p4.Note)
	}
}
