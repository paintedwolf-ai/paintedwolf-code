package sourcenav_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcenav"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	os.Exit(m.Run())
}

var everyPolicy = map[string]bool{
	sourcenav.PolicyReadContext: true, sourcenav.PolicyAreaContext: true,
}

func warmGoGrammar(t *testing.T) {
	t.Helper()
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))
}

func listed(files, dirs int, guides ...string) func(context.Context) guidance.SourceNavDirectory {
	return func(context.Context) guidance.SourceNavDirectory {
		return guidance.SourceNavDirectory{Files: files, Dirs: dirs, Known: true, NearestGuides: guides}
	}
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

	svc := sourcenav.NewService(nil)

	// Mid-body slice missing name line -> missing_name variant within 25 ms default cap.
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s1",
		TurnID:          "turn-1",
		CallerID:        "c1",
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
	if note.Path != "demo.go" || !strings.Contains(note.Summary, "3-8") {
		t.Fatalf("got %q for %s, want lines 3-8 of demo.go", note.Summary, note.Path)
	}
	if note.Summary == "" || len(note.Summary) > guidance.MaxSourceNavigationNoteBytes {
		t.Fatalf("invalid summary length %d (max %d)", len(note.Summary), guidance.MaxSourceNavigationNoteBytes)
	}

	// Distinct invocation in the SAME turn is deduplicated per unit across variants.
	if dup, dupOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s1",
		TurnID:          "turn-1",
		CallerID:        "c1",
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
		EnabledPolicies: everyPolicy,
		SessionID:       "s1",
		TurnID:          "turn-2",
		CallerID:        "c1",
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
	if !bOK || bNote.Variant != sourcenav.VariantMissingBoundary || !strings.Contains(bNote.Summary, "3-8") {
		t.Fatalf("expected missing_boundary 3-8 on next turn, got ok=%v note=%+v", bOK, bNote)
	}

	// Complete unit yields no note (and does not climb to outer ancestor).
	if fullNote, fullOK := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s1",
		TurnID:          "turn-3",
		CallerID:        "c1",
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
	svc := sourcenav.NewService(nil)
	in := sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-rel",
		TurnID:          "turn-1",
		CallerID:        "c1",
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

	svc := sourcenav.NewService(nil)
	note, ok := evalAndCommit(t, svc, sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-md",
		TurnID:          "t1",
		CallerID:        "c1",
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
	if !strings.Contains(note.Summary, "51-68") {
		t.Fatalf("got %q, want lines 51-68", note.Summary)
	}
}

// A canceled call gives no note and claims nothing, whichever step it is
// canceled in.
func TestCanceledCallLeavesNoClaim(t *testing.T) {
	warmGoGrammar(t)
	source := []byte("package pkg\nfunc Work(x int) int {\n\ty := x\n\treturn y + 2\n}\n")
	for _, step := range []string{"before the read note", "before the folder note", "in the folder listing"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			policy, observation := sourcenav.PolicyReadContext, guidance.SourceNavObservation{Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "pkg/work.go", Revision: "r2", FirstLine: 3, LastLine: 3, SourceBytes: source,
			}}}
			if step != "before the read note" {
				policy, observation = sourcenav.PolicyAreaContext, guidance.SourceNavObservation{AreaReads: []guidance.SourceNavAreaRead{{
					RootID: "r1", ViewID: "v1", Dir: "pkg", ObservedLines: 10, Directory: func(ctx context.Context) guidance.SourceNavDirectory {
						if step == "in the folder listing" {
							cancel()
						}
						return listed(2, 0)(ctx)
					},
				}}}
			}
			if step != "in the folder listing" {
				cancel()
			}
			svc := sourcenav.NewService(nil)
			svc.BeginTurn("s-cancel", "t1")
			in := sourcenav.EvaluateInput{EnabledPolicies: everyPolicy, SessionID: "s-cancel", TurnID: "t1", CallerID: "c1", Observation: observation}
			if p, _ := svc.Prepare(ctx, in); p.HasNote() {
				t.Fatalf("canceled call gave %+v", p.Note)
			}
			if p, _ := svc.Prepare(t.Context(), in); p.Note.Policy != policy {
				t.Fatalf("the canceled call left a claim: %+v", p.Note)
			}
		})
	}
}

// The same reads give the same note however long a step takes, so a slow
// machine and a resumed turn see what a fast one saw.
func TestNoteFollowsFromFactsNotFromSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		note := func(session string, delay time.Duration) sourcenav.Note {
			got, _ := evalAndCommit(t, sourcenav.NewService(nil), sourcenav.EvaluateInput{
				EnabledPolicies: everyPolicy, SessionID: session, TurnID: "t1", CallerID: "c1",
				Observation: guidance.SourceNavObservation{AreaReads: []guidance.SourceNavAreaRead{{
					RootID: "r1", ViewID: "v1", Dir: "pkg", ObservedLines: 10, Directory: func(ctx context.Context) guidance.SourceNavDirectory {
						time.Sleep(delay)
						return listed(2, 1, "README.md")(ctx)
					},
				}}},
			})
			return got
		}
		fast, slow := note("fast", 0), note("slow", time.Hour)
		if fast.Policy != sourcenav.PolicyAreaContext || slow != fast {
			t.Fatalf("a slow listing changed the note:\n%+v\n%+v", slow, fast)
		}
	})
}

// Two calls that read in one folder at once give one note, and the second does
// not wait for the first one's listing.
func TestParallelCallsGiveOneFolderNote(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	svc := sourcenav.NewService(nil)
	svc.BeginTurn("s-par", "turn-1")
	input := func(list func(context.Context) guidance.SourceNavDirectory) sourcenav.EvaluateInput {
		return sourcenav.EvaluateInput{
			EnabledPolicies: everyPolicy, SessionID: "s-par", TurnID: "turn-1", CallerID: "c1",
			Observation: guidance.SourceNavObservation{AreaReads: []guidance.SourceNavAreaRead{{
				RootID: "r1", ViewID: "v1", Dir: "internal/pkg", ObservedLines: 10, Directory: list,
			}}},
		}
	}
	first := make(chan bool, 1)
	go func() {
		p, _ := svc.Prepare(t.Context(), input(func(ctx context.Context) guidance.SourceNavDirectory {
			close(started)
			<-release
			return listed(4, 0)(ctx)
		}))
		svc.Settle(p, true, p.HasNote())
		first <- p.HasNote()
	}()
	<-started
	second, _ := svc.Prepare(t.Context(), input(listed(4, 0)))
	svc.Settle(second, true, second.HasNote())
	close(release)
	if held := <-first; !second.HasNote() || held {
		t.Fatalf("second call noted %v, first %v; want only the second", second.HasNote(), held)
	}
}

func TestLateSettlementDoesNotEvictActiveTurnOrRepopulateClearedSession(t *testing.T) {
	warmGoGrammar(t)
	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\tz := x + y\n\t_ = z\n}\n"
	svc := sourcenav.NewService(nil)

	// 1. Prepare turn A (read + area), do not settle yet.
	readA := sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-late",
		TurnID:          "turn-A",
		CallerID:        "c1",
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
		EnabledPolicies: everyPolicy,
		SessionID:       "s-late",
		TurnID:          "turn-A",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-A-area",
			AreaReads: []guidance.SourceNavAreaRead{{
				RootID: "r1", ViewID: "v1", Dir: "internal/keep",
				ObservedLines: 10, Directory: listed(3, 0),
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
	svc := sourcenav.NewService(nil)

	firstHalf := sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-dist",
		TurnID:          "turn-1",
		CallerID:        "c1",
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

func TestAreaContextAggregationDeduplicatesOverlappingWindowsAndTruncatedCounts(t *testing.T) {
	svc := sourcenav.NewService(nil)
	svc.BeginTurn("s-agg", "t1")

	// pkgA has two overlapping reads (1..20 and 10..25 => 25 distinct lines, NOT 36).
	// pkgB has one read (1..30 => 30 distinct lines) with a truncated listing.
	// True distinct-line aggregation MUST pick pkgB and format truncated counts with "+".
	cand, ok := svc.Prepare(t.Context(), sourcenav.EvaluateInput{
		EnabledPolicies: everyPolicy,
		SessionID:       "s-agg",
		TurnID:          "t1",
		CallerID:        "coordinator",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-agg",
			TurnID:       "t1",
			CallerID:     "coordinator",
			AreaReads: []guidance.SourceNavAreaRead{
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgA", Path: "pkgA/a.go", Revision: "rev1",
					FirstLine: 1, LastLine: 20, ObservedLines: 20, Directory: listed(3, 1),
				},
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgA", Path: "pkgA/a.go", Revision: "rev1",
					FirstLine: 10, LastLine: 25, ObservedLines: 16, Directory: listed(3, 1),
				},
				{
					RootID: "r1", ViewID: "primary", Dir: "pkgB", Path: "pkgB/b.go", Revision: "rev2",
					FirstLine: 1, LastLine: 30, ObservedLines: 30,
					Directory: func(context.Context) guidance.SourceNavDirectory {
						return guidance.SourceNavDirectory{Files: 256, Dirs: 2, Known: true, Truncated: true}
					},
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

	for _, policy := range []string{sourcenav.PolicyAreaContext, sourcenav.PolicyReadContext} {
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
