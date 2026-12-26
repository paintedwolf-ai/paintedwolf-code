package workerworkspace

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestBeforeWorkerWriteRecordsInvestigateSurface(t *testing.T) {
	mgr := New(nil, nil, nil)
	touches := mgr.Touches

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job-1",
			HandoffSessionID: "parent",
			HandoffAgentID:   "job-1"},
		Turn: tools.InvocationTurn{TurnSurfaceID: toolcontract.SurfaceImplementInvestigate},
	}
	testutil.FailErr(t, "record worker write", mgr.BeforeWorkerWrite(context.Background(), tctx, "src/foo.go"))
	if got := touches.Paths("job-1"); len(got) != 1 || got[0] != "src/foo.go" {
		t.Fatalf("investigate worker touches = %v want [src/foo.go]", got)
	}
}

func TestBeforeWorkerWriteRecordsWorkerTouchOnOrchestrateSurface(t *testing.T) {
	mgr := New(nil, nil, nil)
	touches := mgr.Touches

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job-1",
			HandoffSessionID: "parent",
			HandoffAgentID:   "job-1"},
		Turn: tools.InvocationTurn{TurnSurfaceID: "implement_dispatch"},
	}
	testutil.FailErr(t, "record worker write", mgr.BeforeWorkerWrite(context.Background(), tctx, "src/foo.go"))
	if got := touches.Paths("job-1"); len(got) != 1 || got[0] != "src/foo.go" {
		t.Fatalf("worker touch paths = %v want [src/foo.go]", got)
	}
}

type staticSessionProjectDirs map[string]string

func (m staticSessionProjectDirs) ProjectDir(_ context.Context, sessionID string) (string, error) {
	return m[sessionID], nil
}

func TestBeforeWorkerWriteReportsAutomaticOverlapOncePerPairAndFile(t *testing.T) {
	wantBlocked := guidance.RecordOutcomeNotice{
		Relation: string(recordrelations.PathReservations),
		RowID:    "src/shared.go",
		Outcome:  "blocked",
	}
	wantOverlapReserved := guidance.RecordOutcomeNotice{
		Relation: string(recordrelations.PathReservations),
		RowID:    "src/shared.go",
		Outcome:  "overlap_reserved",
	}

	setup := func(t *testing.T) (*Service, *call.SQLManager) {
		t.Helper()
		rawDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "overlap.db"))
		projA := filepath.Join(t.TempDir(), "proj-a")
		projB := filepath.Join(t.TempDir(), "proj-b")
		testdbseed.InsertSessionWithRoot(t, rawDB, "chat-1", testdbseed.DefaultProjectID, projA)
		testdbseed.InsertSession(t, rawDB, "chat-2", testdbseed.DefaultProjectID)
		_, err := rawDB.ExecContext(t.Context(), `UPDATE sessions SET workspace_path = ? WHERE id = ?`, projA, "chat-2")
		testutil.FailErr(t, "set chat-2 workspace_path", err)
		testdbseed.InsertSessionWithRoot(t, rawDB, "other-proj-chat", "proj-b", projB)
		calls := call.NewSQLManager(rawDB, staticSessionProjectDirs{
			"chat-1":          projA,
			"chat-2":          projA,
			"other-proj-chat": projB,
		})
		svc := New(nil, nil, nil)
		svc.SetCalls(calls)
		return svc, calls
	}

	writeAs := func(t *testing.T, svc *Service, projectID, sessionID, jobID, relPath string) []guidance.RecordOutcomeNotice {
		t.Helper()
		out := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:        projectID,
				WorkerJobID:      jobID,
				HandoffSessionID: sessionID,
				HandoffAgentID:   jobID,
			},
			Effects: tools.InvocationEffects{Out: out},
		}
		testutil.FailErr(t, "BeforeWorkerWrite "+jobID, svc.BeforeWorkerWrite(t.Context(), tctx, relPath))
		return out.Facts.RecordOutcomeNotices
	}

	// 1. Both orders (A then B; B then A), same chat and second chat on same project,
	//    plus 10 repeated writes producing only 1 notice.
	for _, tc := range []struct {
		name       string
		firstSess  string
		firstJob   string
		secondSess string
		secondJob  string
	}{
		{"same_chat_A_then_B", "chat-1", "job-a", "chat-1", "job-b"},
		{"same_chat_B_then_A", "chat-1", "job-b", "chat-1", "job-a"},
		{"second_chat_A_then_B", "chat-1", "job-a", "chat-2", "job-b"},
		{"second_chat_B_then_A", "chat-2", "job-b", "chat-1", "job-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := setup(t)
			if notices := writeAs(t, svc, "proj-a", tc.firstSess, tc.firstJob, "src/shared.go"); len(notices) != 0 {
				t.Fatalf("first writer got notices %+v, want none", notices)
			}
			// 10 writes by the second writer: notice arrives once on write #1, never again.
			total := 0
			for i := range 10 {
				notices := writeAs(t, svc, "proj-a", tc.secondSess, tc.secondJob, "src/shared.go")
				if i == 0 {
					if !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantBlocked}) {
						t.Fatalf("second writer write 0 notices = %+v, want [%+v]", notices, wantBlocked)
					}
				} else if len(notices) != 0 {
					t.Fatalf("second writer write %d got repeat notices %+v", i, notices)
				}
				total += len(notices)
			}
			if total != 1 {
				t.Fatalf("10 overlapping writes produced %d notices, want 1", total)
			}
			// Different project does not overlap.
			if notices := writeAs(t, svc, "proj-b", "other-proj-chat", "job-other", "src/shared.go"); len(notices) != 0 {
				t.Fatalf("other project writer got notices %+v, want none", notices)
			}
		})
	}

	// 2. Hold released after first worker changed the file: second worker gets
	//    the reservation and receives truthful overlap_reserved notice (not blocked).
	t.Run("hold_released_before_second_write", func(t *testing.T) {
		svc, calls := setup(t)
		if notices := writeAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-a first write notices = %+v, want none", notices)
		}
		testutil.FailErr(t, "release job-a hold", calls.Release(t.Context(), "chat-1", []string{"src/shared.go"}, "job-a"))
		if notices := writeAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantOverlapReserved}) {
			t.Fatalf("job-b write after job-a released hold = %+v, want [%+v]", notices, wantOverlapReserved)
		}
		// Repeat write by job-b is not told again.
		if notices := writeAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-b second write got repeat notices %+v", notices)
		}
	})

	// 3. Two simultaneous first writes: at least one worker is always told.
	t.Run("concurrent_first_writes_always_tell_at_least_one", func(t *testing.T) {
		for round := range 40 {
			svc, _ := setup(t)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var noticesA, noticesB []guidance.RecordOutcomeNotice
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				noticesA = writeAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go")
			}()
			go func() {
				defer wg.Done()
				<-start
				noticesB = writeAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go")
			}()
			close(start)
			wg.Wait()
			if len(noticesA) == 0 && len(noticesB) == 0 {
				t.Fatalf("round %d: neither concurrent writer was told of overlap", round)
			}
		}
	})

	// 4. Write without Effects.Out does not consume the one-time overlap mark.
	t.Run("nil_out_does_not_mark_notified", func(t *testing.T) {
		svc, _ := setup(t)
		_ = writeAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go")
		nilOutCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:        "proj-a",
				WorkerJobID:      "job-b",
				HandoffSessionID: "chat-2",
				HandoffAgentID:   "job-b",
			},
		}
		testutil.FailErr(t, "BeforeWorkerWrite nil out", svc.BeforeWorkerWrite(t.Context(), nilOutCtx, "src/shared.go"))
		if notices := writeAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantBlocked}) {
			t.Fatalf("write after nil-Out write got %+v, want [%+v]", notices, wantBlocked)
		}
	})

	// 5. Missing project_id is an error when reserving, never a fallback key.
	t.Run("missing_project_id_errors", func(t *testing.T) {
		svc, _ := setup(t)
		badCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				WorkerJobID:      "job-a",
				HandoffSessionID: "chat-1",
				HandoffAgentID:   "job-a",
			},
		}
		if err := svc.BeforeWorkerWrite(t.Context(), badCtx, "src/shared.go"); err == nil {
			t.Fatal("expected error for missing project_id, got nil")
		}
	})

	// 6. Multi-root touches key by (rootID, exactPath): x.go in A overlaps @A/x.go
	//    from B, while x.go in A does not overlap x.go in B.
	t.Run("multi_root_same_and_distinct_folders", func(t *testing.T) {
		svc, _ := setup(t)
		dirA, dirB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
		roots := []projectroot.RootRef{
			{ID: "root-a", Label: "A", Path: dirA, IsPrimary: true},
			{ID: "root-b", Label: "B", Path: dirB},
		}
		writeInRoot := func(sessionID, jobID, activeRootID, relPath string) []guidance.RecordOutcomeNotice {
			out := &tools.ToolInvocationOut{}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{
					ProjectID:        "proj-a",
					WorkerJobID:      jobID,
					HandoffSessionID: sessionID,
					HandoffAgentID:   jobID,
				},
				Source: tools.InvocationSource{
					Roots:        roots,
					ActiveRootID: activeRootID,
				},
				Effects: tools.InvocationEffects{Out: out},
			}
			testutil.FailErr(t, "BeforeWorkerWrite "+jobID+" "+relPath, svc.BeforeWorkerWrite(t.Context(), tctx, relPath))
			return out.Facts.RecordOutcomeNotices
		}

		// Chat 1 active in A writes x.go -> no overlap.
		if notices := writeInRoot("chat-1", "job-a", "root-a", "x.go"); len(notices) != 0 {
			t.Fatalf("chat-1 x.go in A notices = %+v, want none", notices)
		}
		// Chat 2 active in B writes x.go (in B, different root) -> no overlap.
		// Release job-a's display-path reservation first so we isolate touch keying
		// for x.go in B vs @A/x.go in B.
		if notices := writeInRoot("chat-2", "job-b", "root-b", "y.go"); len(notices) != 0 {
			t.Fatalf("chat-2 y.go in B notices = %+v, want none", notices)
		}
		// Chat 2 active in B writes @A/x.go (same root-a + x.go) -> overlap!
		wantAtA := guidance.RecordOutcomeNotice{
			Relation: string(recordrelations.PathReservations),
			RowID:    "@A/x.go",
			Outcome:  "overlap_reserved",
		}
		if notices := writeInRoot("chat-2", "job-b", "root-b", "@A/x.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantAtA}) {
			t.Fatalf("chat-2 @A/x.go notices = %+v, want [%+v]", notices, wantAtA)
		}

		// Distinct folder test without reservation collision: job-a touches z.go in A,
		// job-b touches z.go in B (with calls=nil so only touch keying decides) -> no overlap.
		touchOnly := New(nil, nil, nil)
		writeTouch := func(jobID, activeRootID, relPath string) []guidance.RecordOutcomeNotice {
			out := &tools.ToolInvocationOut{}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{ProjectID: "proj-a", WorkerJobID: jobID},
				Source:   tools.InvocationSource{Roots: roots, ActiveRootID: activeRootID},
				Effects:  tools.InvocationEffects{Out: out},
			}
			testutil.FailErr(t, "touch "+jobID, touchOnly.BeforeWorkerWrite(t.Context(), tctx, relPath))
			return out.Facts.RecordOutcomeNotices
		}
		if notices := writeTouch("job-a", "root-a", "z.go"); len(notices) != 0 {
			t.Fatalf("job-a z.go in A = %+v, want none", notices)
		}
		if notices := writeTouch("job-b", "root-b", "z.go"); len(notices) != 0 {
			t.Fatalf("job-b z.go in B overlapped z.go in A: %+v", notices)
		}
	})
}
