package sourcenav_test

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func assertFinalFramedWithin(t *testing.T, ctx context.Context, note sourcenav.Note, maxBodyBytes int) {
	t.Helper()
	framed, err := guidance.RenderPolicyCopy(ctx, note.Policy, "warn", map[string]string{"what": note.Summary}, nil)
	if err != nil {
		t.Fatalf("RenderPolicyCopy(%s): %v", note.Policy, err)
	}
	if !utf8.ValidString(framed) {
		t.Fatalf("framed note is invalid UTF-8: %q", framed)
	}
	if len(framed) > maxBodyBytes {
		t.Fatalf("framed %s note = %d bytes, exceeds available %d bytes:\n%s", note.Policy, len(framed), maxBodyBytes, framed)
	}
	if len(framed)+1 > guidance.MaxSourceNavigationNoteBytes {
		t.Fatalf("framed %s note + separator = %d bytes, exceeds MaxNoteBytes (%d):\n%s", note.Policy, len(framed)+1, guidance.MaxSourceNavigationNoteBytes, framed)
	}
}

func TestFinalFramedNoteBoundedAcrossAllVariants(t *testing.T) {
	warmGoGrammar(t)

	// Long path with bidi and control characters that expand under CT12 escaping.
	longPath := strings.Repeat("dir/", 12) + "file\u202e\tname`x.go"
	longName := "VeryLongFunctionNameWithEscaped" + strings.Repeat("Segment", 8)
	goSrc := "package demo\n\nfunc " + longName + "() {\n\ta := 1\n\tb := 2\n\tc := a + b\n\t_ = c\n}\n"

	svc := sourcenav.NewService(nil, nil, nil)
	svc.BeginTurn("s-frame", "t-1")
	budget := guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes)
	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		Budget: budget,
	})

	// 1. SOURCE_READ_CONTEXT with long escaped path & name.
	p, ok := svc.Prepare(ctx, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-frame",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-read",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        longPath,
				Revision:    "rev1",
				FirstLine:   5,
				LastLine:    6,
				SourceBytes: []byte(goSrc),
			}},
		},
	})
	if ok && p.HasNote() {
		assertFinalFramedWithin(t, ctx, p.Note, guidance.MaxSourceNavigationNoteBytes-1)
		svc.Settle(p, true, true)
	}

	// 2. Reduced remaining shared budget (only 160 bytes left in combined budget).
	tightBudget := guidance.NewOptionalAdvisoryBudget(160)
	tightCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		Budget: tightBudget,
	})
	simpleSrc := "package demo\n\nfunc Alpha() {\n\ta := 1\n\tb := 2\n\tc := a + b\n\t_ = c\n}\n"
	svc.BeginTurn("s-tight", "t-1")
	p2, ok := svc.Prepare(tightCtx, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-tight",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-tight",
			Reads: []guidance.SourceNavReadWindow{{
				RootID:      "r1",
				ViewID:      "v1",
				Path:        "pkg/alpha.go",
				Revision:    "rev1",
				FirstLine:   5,
				LastLine:    6,
				SourceBytes: []byte(simpleSrc),
			}},
		},
	})
	if ok && p2.HasNote() {
		assertFinalFramedWithin(t, tightCtx, p2.Note, 159)
		svc.Settle(p2, true, true)
	}

	// 3. SOURCE_AREA_CONTEXT with long pointer & directory name.
	pub := &stubPublisher{pointer: "@output/reach/very-long-reach-pointer-identifier-1234567890.txt", ok: true}
	areaSvc := sourcenav.NewService(nil, nil, pub)
	areaSvc.BeginTurn("s-area-frame", "t-1")
	p3, ok := areaSvc.Prepare(ctx, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-area-frame",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-area",
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID:        "r1",
				ViewID:        "v1",
				Dir:           strings.Repeat("nested/", 8) + "area",
				Path:          strings.Repeat("nested/", 8) + "area/a.go",
				Revision:      "rev1",
				FirstLine:     1,
				LastLine:      20,
				ObservedLines: 20,
				Directory:     listed(12, 3, "AGENTS.md", "README.md"),
			}},
		},
	})
	if ok && p3.HasNote() {
		assertFinalFramedWithin(t, ctx, p3.Note, guidance.MaxSourceNavigationNoteBytes-1)
		areaSvc.Settle(p3, true, true)
	}
}

func TestCompleteDeliveredLineIntervalBoundaries(t *testing.T) {
	src := []byte("line1\nline2\nline3\nline4")
	cases := []struct {
		name      string
		data      []byte
		start     int
		end       int
		wantFirst int
		wantLast  int
		wantClip  bool
	}{
		{name: "full lines with newline", data: src, start: 0, end: 12, wantFirst: 1, wantLast: 2},
		{name: "line up to newline without newline", data: src, start: 0, end: 11, wantFirst: 1, wantLast: 2},
		{name: "line up to a carriage return and newline", data: []byte("a\r\nb\r\nc"), start: 0, end: 4, wantFirst: 1, wantLast: 2},
		{name: "line up to a lone carriage return", data: []byte("a\rb\nc"), start: 0, end: 1, wantClip: true},
		{name: "truncated trailing line excluded", data: src, start: 0, end: 14, wantFirst: 1, wantLast: 2},
		{name: "mid-line start excluded", data: src, start: 2, end: 18, wantFirst: 2, wantLast: 3},
		{name: "eof without trailing newline is complete", data: src, start: 18, end: len(src), wantFirst: 4, wantLast: 4},
		{name: "single truncated line is clipped", data: src, start: 0, end: 3, wantClip: true},
		{name: "mid-line to mid-line same line is clipped", data: src, start: 1, end: 4, wantClip: true},
		{name: "mid-utf8 end is clipped", data: []byte("αβ\n"), start: 0, end: 1, wantClip: true},
		{name: "mid-utf8 start is clipped", data: []byte("αβ\n"), start: 1, end: 5, wantClip: true},
		{name: "valid utf8 full line", data: []byte("αβ\nγδ\n"), start: 0, end: 5, wantFirst: 1, wantLast: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, last, clipped := sourcenav.CompleteDeliveredLineInterval(tc.data, int64(tc.start), int64(tc.end))
			if clipped != tc.wantClip || first != tc.wantFirst || last != tc.wantLast {
				t.Fatalf("got (%d, %d, clipped=%v), want (%d, %d, clipped=%v)",
					first, last, clipped, tc.wantFirst, tc.wantLast, tc.wantClip)
			}
		})
	}
}

func TestDetectGeneratedSourceAuthoritative(t *testing.T) {
	cases := []struct {
		name string
		lang string
		src  string
		want sourcenav.GeneratedStatus
	}{
		{
			name: "go standard generated header",
			lang: "go",
			src:  "// Code generated by protoc-gen-go. DO NOT EDIT.\npackage pb\n",
			want: sourcenav.GeneratedDeclared,
		},
		{
			name: "go ordinary comment discussing generated artifacts stays unknown",
			lang: "go",
			src:  "// This file is not generated; do not edit generated fixtures by hand.\npackage demo\n",
			want: sourcenav.GeneratedUnknown,
		},
		{
			name: "go multiline raw string literal containing marker stays unknown",
			lang: "go",
			src:  "package demo\n\nconst fixture = `\n// Code generated by foo. DO NOT EDIT.\n`\n",
			want: sourcenav.GeneratedUnknown,
		},
		{
			name: "go marker after package clause is not a Go generated header",
			lang: "go",
			src:  "package demo\n\n// Code generated by foo. DO NOT EDIT.\nfunc F() {}\n",
			want: sourcenav.GeneratedUnknown,
		},
		{
			name: "non-go language without exact declaration stays unknown",
			lang: "python",
			src:  "# @generated — do not edit\ndef foo():\n    return 1\n",
			want: sourcenav.GeneratedUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sourcenav.DetectGeneratedSource(tc.lang, []byte(tc.src)); got != tc.want {
				t.Fatalf("DetectGeneratedSource(%q) = %v, want %v", tc.lang, got, tc.want)
			}
		})
	}
}

func TestWriteCallsChainCollapseAndDiscontinuity(t *testing.T) {
	warmGoGrammar(t)
	vA := []byte("package demo\n\nfunc Target() {}\n")
	vB := []byte("package demo\n\nfunc Target(x int) {}\n")
	callerSrc := []byte("package demo\n\nfunc Use() { Target() }\n")

	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	manifest := navcapture.CaptureManifest{
		ScopeID:    "r1",
		ViewID:     "v1",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinned(t, "r1", "target.go", vB),
			pinned(t, "r1", "other.go", vB),
			pinned(t, "r1", "caller.go", callerSrc),
		},
	}
	pub := &stubPublisher{pointer: "@output/reach/w.txt", ok: true}
	svc := sourcenav.NewService(captures, stubManifests{manifest: manifest, ok: true}, pub)

	// 1. Delete then recreate with identical bytes (A -> delete -> A) yields zero net diff -> no note.
	if note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-write",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-del-recreate",
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "v1", Path: "target.go", BeforeRevision: "revA", AfterAbsent: true, BeforeBytes: vA},
				{RootID: "r1", ViewID: "v1", Path: "target.go", BeforeAbsent: true, AfterRevision: "revA", AfterBytes: vA},
			},
		},
	}); ok {
		t.Fatalf("expected no note for A -> delete -> A rollback, got %+v", note)
	}

	// 2. Failed-write discontinuity on target.go breaks ONLY target.go while preserving proven other.go.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-write",
		TurnID:          "t-2",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-partial",
			Writes: []guidance.SourceNavCommittedWrite{
				{RootID: "r1", ViewID: "v1", Path: "target.go", BeforeRevision: "revA", AfterRevision: "revB", BeforeBytes: vA, AfterBytes: vB},
				{RootID: "r1", ViewID: "v1", Path: "target.go"}, // discontinuity marker from failed stage
				{RootID: "r1", ViewID: "v1", Path: "other.go", BeforeRevision: "revOtherA", AfterRevision: "revOtherB", BeforeBytes: vA, AfterBytes: vB},
			},
		},
	})
	if !ok {
		t.Fatalf("expected proven write on other.go to emit note despite target.go failure")
	}
	if note.Path != "other.go" {
		t.Fatalf("expected note for proven other.go, got path %q", note.Path)
	}
}

func TestDisplaySanitizationAndExactPathIdentity(t *testing.T) {
	warmGoGrammar(t)
	goSrc := []byte("package demo\n\nfunc Outer() {\n\ta := 1\n\tb := 2\n\tc := a + b\n\t_ = c\n}\n")
	svc := sourcenav.NewService(nil, nil, nil)

	// Two distinct paths whose display spellings would collide if invisible/whitespace were stripped or collapsed:
	// path1 has U+200B zero-width space + bidi RLO U+202E; path2 has literal `\u200b` + `\u202e`.
	path1 := "pkg/a\u200b\u202eb.go"
	path2 := `pkg/a\u200b\u202eb.go`
	// Also test valid whitespace preservation: single vs double space.
	pathSpace1 := "pkg/a b.go"
	pathSpace2 := "pkg/a  b.go"

	n1, ok1 := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-id",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: path1, Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	})
	if !ok1 {
		t.Fatalf("expected note for path1")
	}
	for _, r := range n1.Summary {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) || r == '`' {
			t.Fatalf("unsafe rune %U leaked into summary %q", r, n1.Summary)
		}
	}
	if n1.Path != path1 {
		t.Fatalf("exact path identity lost: got %q, want %q", n1.Path, path1)
	}

	// path2 must NOT be deduplicated against path1 despite colliding display spelling.
	n2, ok2 := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-id",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: path2, Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	})
	if !ok2 {
		t.Fatalf("expected distinct note for path2 (must not collide with path1)")
	}
	if n2.Path != path2 {
		t.Fatalf("note for %q, want %q", n2.Path, path2)
	}

	// Distinct valid-whitespace paths must remain distinct in both identity and display.
	ns1, oks1 := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-id",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-s1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: pathSpace1, Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	})
	ns2, oks2 := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-id",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-s2",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: pathSpace2, Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	})
	if !oks1 || !oks2 || ns1.Path != pathSpace1 || ns2.Path != pathSpace2 || ns1.Summary == ns2.Summary {
		t.Fatalf("valid whitespace paths collided: ns1=(%v,%q,%q) ns2=(%v,%q,%q)",
			oks1, ns1.Path, ns1.Summary, oks2, ns2.Path, ns2.Summary)
	}
}

func TestTurnLifecycleFencesLatePrepareSettleAndCancel(t *testing.T) {
	warmGoGrammar(t)
	goSrc := []byte("package demo\n\nfunc Outer() {\n\ta := 1\n\tb := 2\n\tc := a + b\n\t_ = c\n}\n")
	vA := []byte("package demo\n\nfunc Target() {}\n")
	vB := []byte("package demo\n\nfunc Target(x int) {}\n")
	callerSrc := []byte("package demo\n\nfunc Use() { Target() }\n")

	enteredOldPrepare := make(chan struct{})
	releaseOldPrepare := make(chan struct{})

	captures := navcapture.NewCaptureIndex(nil, nil, 32, 1<<20)
	manifest := navcapture.CaptureManifest{
		ScopeID:    "r1",
		ViewID:     "v1",
		Revision:   1,
		Enumerated: true,
		Files: []navcapture.PinnedFile{
			pinned(t, "r1", "target.go", vB),
			pinned(t, "r1", "caller.go", callerSrc),
		},
	}
	manifests := stubManifests{
		manifest: manifest,
		ok:       true,
		onCall: func(ctx context.Context) {
			select {
			case enteredOldPrepare <- struct{}{}:
			default:
			}
			select {
			case <-releaseOldPrepare:
			case <-ctx.Done():
			}
		},
	}
	svc := sourcenav.NewService(captures, manifests, &stubPublisher{pointer: "@output/reach/t.txt", ok: true})

	// Use non-monotonic opaque turn IDs ("turn-z" followed by "turn-a") to prove no lexical ordering is used.
	svc.BeginTurn("s-turn", "turn-z")

	// Start an in-flight Prepare on turn-z that blocks inside SnapshotManifest.
	type prepRes struct {
		p  sourcenav.PendingNote
		ok bool
	}
	oldDone := make(chan prepRes, 1)
	go func() {
		p, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
			EnabledPolicies: everyPolicy,
			SessionID:       "s-turn",
			TurnID:          "turn-z",
			CallerID:        "c1",
			Observation: guidance.SourceNavObservation{
				InvocationID: "inv-old-inflight",
				Writes: []guidance.SourceNavCommittedWrite{{
					RootID: "r1", ViewID: "v1", Path: "target.go",
					BeforeRevision: "revA", AfterRevision: "revB", BeforeBytes: vA, AfterBytes: vB,
				}},
			},
		})
		oldDone <- prepRes{p: p, ok: ok}
	}()
	<-enteredOldPrepare

	// Advance to newer turn "turn-a" (lexically smaller than "turn-z") and establish current-turn read state.
	svc.BeginTurn("s-turn", "turn-a")
	if _, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-turn",
		TurnID:          "turn-a",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-cur-1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	}); !ok {
		t.Fatalf("expected initial read note in turn-a")
	}

	// 1. Delayed FIRST Prepare for a previously unseen older turn ("turn-unseen-older")
	//    and late Prepare for "turn-z" must BOTH be fenced without resetting turn-a's dedup state.
	for _, staleTurn := range []string{"turn-z", "turn-unseen-older"} {
		if lateP, lateOK := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
			EnabledPolicies: everyPolicy,
			SessionID:       "s-turn",
			TurnID:          staleTurn,
			CallerID:        "c1",
			Observation: guidance.SourceNavObservation{
				InvocationID: "inv-late-" + staleTurn,
				Reads: []guidance.SourceNavReadWindow{{
					RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
					FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
				}},
			},
		}); lateOK || lateP.HasNote() {
			t.Fatalf("late Prepare for non-active turn %q must be fenced, got (%+v, %v)", staleTurn, lateP, lateOK)
		}
	}

	// Delayed EndTurn for turn-z while turn-a is active must be a no-op.
	svc.EndTurn("s-turn", "turn-z")

	// 2. Release in-flight turn-z Prepare; finalize must fence it and late Settle must not disturb turn-a.
	close(releaseOldPrepare)
	old := <-oldDone
	if old.ok || old.p.HasNote() {
		t.Fatalf("in-flight Prepare from superseded turn-z must be fenced on finalize, got (%+v, %v)", old.p, old.ok)
	}
	svc.Settle(old.p, true, true)

	// 3. Cancelled Prepare in turn-a must not reset turn-a's state.
	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if cp, cok := svc.Prepare(cancelCtx, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-turn",
		TurnID:          "turn-a",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-cancelled",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 1, LastLine: 8, SourceBytes: goSrc,
			}},
		},
	}); cok && cp.HasNote() {
		t.Fatalf("cancelled Prepare must not emit a note")
	}

	// turn-a still remembers that it delivered Outer (lines 3-8), so lines 5-6
	// again are a duplicate.
	if dup, dupOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-turn",
		TurnID:          "turn-a",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-cur-2",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	}); dupOK {
		t.Fatalf("turn-a state was reset by late/cancelled activity; duplicate note emitted: %+v", dup)
	}

	// 4. After ClearSession, delayed Prepare and Settle must be fenced and must not resurrect disposed state.
	svc.ClearSession("s-turn")
	if disposedP, disposedOK := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-turn",
		TurnID:          "turn-a",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-after-dispose",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 5, LastLine: 6, SourceBytes: goSrc,
			}},
		},
	}); disposedOK || disposedP.HasNote() {
		t.Fatalf("delayed Prepare after ClearSession must not resurrect disposed state, got (%+v, %v)", disposedP, disposedOK)
	}
}
