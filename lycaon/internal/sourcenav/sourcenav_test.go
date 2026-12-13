package sourcenav_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

type stubManifests struct {
	manifest navcapture.CaptureManifest
	ok       bool
}

func (s stubManifests) SnapshotManifest(context.Context, string, string) (navcapture.CaptureManifest, bool) {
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
	note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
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

	// Same unit in same turn is deduplicated across variants.
	if dup, dupOK := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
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
		t.Fatalf("expected per-unit deduplication, got %+v", dup)
	}

	// New turn: opening read shows name (line 3) but misses end (line 8) -> missing_boundary.
	bNote, bOK := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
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
		t.Fatalf("expected missing_boundary note, got ok=%v note=%+v", bOK, bNote)
	}
	if !strings.Contains(bNote.Summary, "3-8") {
		t.Fatalf("missing_boundary summary %q missing extent 3-8", bNote.Summary)
	}

	// Reading the complete unit yields no note (and does not climb to outer ancestor).
	if fullNote, fullOK := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t3",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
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

func TestReadContextMarkdownSectionExtent(t *testing.T) {
	// Acceptance A5: section read of 51-57 with next peer at 69 reports extent 51-68.
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, fmt.Sprintf("preamble line %d", i))
	}
	lines = append(lines, "## Target Section") // line 51
	for i := 52; i <= 68; i++ {
		lines = append(lines, fmt.Sprintf("body line %d", i))
	}
	lines = append(lines, "## Next Peer") // line 69
	lines = append(lines, "peer body")    // line 70
	mdSrc := strings.Join(lines, "\n") + "\n"

	svc := sourcenav.NewService(nil, nil, nil)
	note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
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

func TestReadContextRejectsClippedAndOverWindowLimit(t *testing.T) {
	src := "package p\nfunc F() {\n\t_ = 1\n\t_ = 2\n}\n"
	svc := sourcenav.NewService(nil, nil, nil)
	if _, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Reads: []sourcenav.ReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "p.go",
				Revision:    "r1",
				FirstLine:   3,
				LastLine:    4,
				Clipped:     true,
				SourceBytes: []byte(src),
			}},
		},
	}); ok {
		t.Fatal("clipped read window must be rejected")
	}

	var many []string
	many = append(many, "package p", "func Big() {")
	for i := 0; i < 45; i++ {
		many = append(many, "\t_ = 1")
	}
	many = append(many, "}")
	bigSrc := strings.Join(many, "\n") + "\n"
	if _, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Reads: []sourcenav.ReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "big.go",
				Revision:    "r1",
				FirstLine:   2,
				LastLine:    42, // 41 lines > 40 cap
				SourceBytes: []byte(bigSrc),
			}},
		},
	}); ok {
		t.Fatal("41-line read window must be rejected")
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
	if note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{{
				RootID:        "r1",
				ViewID:        "view-1",
				Path:          "pkg/compute.go",
				BeforeBytes:   []byte(before),
				AfterBytes:    []byte(commentOnly),
				AfterRevision: "rev2",
			}},
		},
		ForegroundBudget: 5 * time.Second,
	}); ok {
		t.Fatalf("comment-only edit must not emit write note, got %+v", note)
	}

	// Body edit across 63 matching files emits bounded write note + progressive list.
	note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t2",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{{
				RootID:        "r1",
				ViewID:        "view-1",
				Path:          "pkg/compute.go",
				BeforeBytes:   []byte(before),
				AfterBytes:    []byte(bodyEdit),
				AfterRevision: "rev3",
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

func TestWriteCallsSameNameAmbiguitySuppressesInlineExample(t *testing.T) {
	before := "package pkg\nfunc Handle(x int) int { return x }\n"
	after := "package pkg\nfunc Handle(x int) int { return x + 1 }\n"
	otherDecl1 := "package a\nfunc Handle() {}\nfunc CallA() { Handle() }\n"
	otherDecl2 := "package b\nfunc Handle() {}\nfunc CallB() { Handle() }\n"

	manifest := navcapture.CaptureManifest{
		ScopeID:    "scope-amb",
		ViewID:     "view-1",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			{RootID: "r1", Path: "pkg/h.go", ContentDigest: "h1", OverlayBytes: []byte(after)},
			{RootID: "r1", Path: "a/a.go", ContentDigest: "a1", OverlayBytes: []byte(otherDecl1)},
			{RootID: "r1", Path: "b/b.go", ContentDigest: "b1", OverlayBytes: []byte(otherDecl2)},
		},
	}
	captures := navcapture.NewCaptureIndex(nil, nil, 64, 4<<20)
	svc := sourcenav.NewService(captures, stubManifests{manifest: manifest, ok: true}, nil)

	note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID: "s1",
		TurnID:    "t1",
		CallerID:  "c1",
		Observation: sourcenav.Observation{
			Writes: []sourcenav.CommittedWrite{{
				RootID:      "r1",
				ViewID:      "view-1",
				Path:        "pkg/h.go",
				BeforeBytes: []byte(before),
				AfterBytes:  []byte(after),
			}},
		},
		ForegroundBudget: 2 * time.Second,
	})
	if !ok || note.Policy != sourcenav.PolicyWriteCalls {
		t.Fatalf("expected SOURCE_WRITE_CALLS note, got ok=%v note=%+v", ok, note)
	}
	if strings.Contains(note.Summary, "e.g.") {
		t.Fatalf("ambiguous same-name write note must suppress inline example: %q", note.Summary)
	}
	if !strings.Contains(note.Summary, "Same-name") {
		t.Fatalf("ambiguous write note must label same-name ambiguity: %q", note.Summary)
	}
}

func TestAreaContextFirstReadDeduplicationAndPriority(t *testing.T) {
	svc := sourcenav.NewService(nil, nil, nil)
	areaObs := sourcenav.Observation{
		AreaReads: []sourcenav.AreaRead{
			{
				RootID:        "r1",
				ViewID:        "v1",
				Dir:           "internal/small",
				ObservedLines: 5,
				DirectFiles:   2,
			},
			{
				RootID:        "r1",
				ViewID:        "v1",
				Dir:           "internal/mainpkg",
				ObservedLines: 20,
				DirectFiles:   8,
				DirectDirs:    2,
				NearestGuides: []string{"AGENTS.md"},
			},
		},
	}

	note, ok := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID:   "s-area",
		TurnID:      "t1",
		CallerID:    "c1",
		Observation: areaObs,
	})
	if !ok || note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT, got ok=%v note=%+v", ok, note)
	}
	if !strings.Contains(note.Summary, "internal/mainpkg") || !strings.Contains(note.Summary, "AGENTS.md") {
		t.Fatalf("unexpected area summary: %q", note.Summary)
	}

	// Second read in internal/mainpkg is deduplicated; falls back to internal/small.
	note2, ok2 := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID:   "s-area",
		TurnID:      "t2",
		CallerID:    "c1",
		Observation: areaObs,
	})
	if !ok2 || !strings.Contains(note2.Summary, "internal/small") {
		t.Fatalf("expected second area internal/small, got ok=%v note=%+v", ok2, note2)
	}

	// ClearSession resets session state.
	svc.ClearSession("s-area")
	note3, ok3 := svc.Evaluate(t.Context(), sourcenav.EvaluateInput{
		SessionID:   "s-area",
		TurnID:      "t3",
		CallerID:    "c1",
		Observation: areaObs,
	})
	if !ok3 || !strings.Contains(note3.Summary, "internal/mainpkg") {
		t.Fatalf("expected internal/mainpkg after ClearSession, got ok=%v note=%+v", ok3, note3)
	}
}
