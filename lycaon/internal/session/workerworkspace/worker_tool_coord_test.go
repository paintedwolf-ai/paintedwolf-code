package workerworkspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWorkerTouchFollowsCommitAndKeepsItsRoot(t *testing.T) {
	for _, surface := range []string{toolcontract.SurfaceImplementInvestigate, "implement_dispatch"} {
		t.Run(surface, func(t *testing.T) {
			mgr := New(nil, nil, nil)
			t.Cleanup(mgr.Close)
			tc := tools.ToolContext{
				Identity: tools.InvocationIdentity{WorkerJobID: "job"},
				Turn:     tools.InvocationTurn{TurnSurfaceID: surface},
				Source: tools.InvocationSource{ActiveRootID: "one", Roots: []projectroot.RootRef{
					{ID: "one", IsPrimary: true}, {ID: "two", Label: "other"},
				}},
			}
			path := layeredfs.QualifiedPath{RootID: "two", Rel: "src/foo.go"}
			testutil.FailErr(t, "reserve worker write", mgr.BeforeWorkerWrite(t.Context(), tc, path.Rel))
			if len(mgr.Touches.Paths("job")) != 0 || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("reservation marked the file private")
			}
			mgr.AfterWorkerWrite(t.Context(), tc, tools.WorkerFileObservationFacts{RootID: path.RootID, RelPath: path.Rel})
			if got := mgr.Touches.Paths("job"); len(got) != 1 || got[0] != "@other/src/foo.go" || resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerPrivate {
				t.Fatalf("committed file missing from private layer or paths %v", got)
			}
			path.RootID = "one"
			if resolveObservationLayer(mgr, nil, "job", path, "") != layeredfs.LayerTrunk {
				t.Fatal("a different root inherited this write")
			}
		})
	}
}

func TestBuildTrunkChangeFromRepoEventDigestsRegularFileWithinLimit(t *testing.T) {
	dir := t.TempDir()
	body := []byte("hello worker workspace\n")
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "hello.txt"), body, 0o600))

	ev := buildTrunkChangeFromRepoEvent("root-1", dir, "hello.txt", repochange.WorktreeChangeContent)
	sum := sha256.Sum256(body)
	wantHash := hex.EncodeToString(sum[:])
	if ev.NewSHA256 != wantHash || ev.NewSize != int64(len(body)) {
		t.Fatalf("trunk change = (sha256=%q size=%d), want (sha256=%q size=%d)", ev.NewSHA256, ev.NewSize, wantHash, len(body))
	}
}

type staticSessionProjectDirs map[string]string

func (m staticSessionProjectDirs) ProjectDir(_ context.Context, sessionID string) (string, error) {
	return m[sessionID], nil
}

func newOverlapTestFixture(t *testing.T) (*Service, *call.SQLManager) {
	t.Helper()
	rawDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "overlap.db"))
	projA := filepath.Join(t.TempDir(), "proj-a")
	projB := filepath.Join(t.TempDir(), "proj-b")
	testdbseed.InsertSessionWithRoot(t, rawDB, "chat-1", testdbseed.DefaultProjectID, projA)
	testdbseed.InsertSession(t, rawDB, "chat-2", testdbseed.DefaultProjectID)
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

func writeOverlapAs(t *testing.T, svc *Service, projectID, sessionID, jobID, relPath string) []guidance.RecordOutcomeNotice {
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
	svc.AfterWorkerWrite(t.Context(), tctx, tools.WorkerFileObservationFacts{RelPath: relPath})
	return out.Facts.RecordOutcomeNotices
}

func TestCommittedWorkerWriteReportsAutomaticOverlapOncePerPairAndFile(t *testing.T) {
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
			svc, _ := newOverlapTestFixture(t)
			if notices := writeOverlapAs(t, svc, "proj-a", tc.firstSess, tc.firstJob, "src/shared.go"); len(notices) != 0 {
				t.Fatalf("first writer got notices %+v, want none", notices)
			}
			total := 0
			for i := range 10 {
				notices := writeOverlapAs(t, svc, "proj-a", tc.secondSess, tc.secondJob, "src/shared.go")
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
			if notices := writeOverlapAs(t, svc, "proj-b", "other-proj-chat", "job-other", "src/shared.go"); len(notices) != 0 {
				t.Fatalf("other project writer got notices %+v, want none", notices)
			}
		})
	}

	// 2. Hold released after first worker changed the file: second worker gets
	//    the reservation and receives truthful overlap_reserved notice (not blocked).
	t.Run("hold_released_before_second_write", func(t *testing.T) {
		svc, calls := newOverlapTestFixture(t)
		if notices := writeOverlapAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-a first write notices = %+v, want none", notices)
		}
		testutil.FailErr(t, "release job-a hold", calls.Release(t.Context(), "chat-1", []string{"src/shared.go"}, "job-a"))
		if notices := writeOverlapAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantOverlapReserved}) {
			t.Fatalf("job-b write after job-a released hold = %+v, want [%+v]", notices, wantOverlapReserved)
		}
		if notices := writeOverlapAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-b second write got repeat notices %+v", notices)
		}
	})
}

func TestCommittedWorkerWriteOverlapConcurrencyAndMultiRoot(t *testing.T) {
	wantBlocked := guidance.RecordOutcomeNotice{
		Relation: string(recordrelations.PathReservations),
		RowID:    "src/shared.go",
		Outcome:  "blocked",
	}

	// 1. Two simultaneous first writes: at least one worker is always told.
	t.Run("concurrent_first_writes_always_tell_at_least_one", func(t *testing.T) {
		for round := range 40 {
			svc, _ := newOverlapTestFixture(t)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var noticesA, noticesB []guidance.RecordOutcomeNotice
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				noticesA = writeOverlapAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go")
			}()
			go func() {
				defer wg.Done()
				<-start
				noticesB = writeOverlapAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go")
			}()
			close(start)
			wg.Wait()
			if len(noticesA) == 0 && len(noticesB) == 0 {
				t.Fatalf("round %d: neither concurrent writer was told of overlap", round)
			}
		}
	})

	// 2. Write without Effects.Out does not consume the one-time overlap mark.
	t.Run("nil_out_does_not_mark_notified", func(t *testing.T) {
		svc, _ := newOverlapTestFixture(t)
		_ = writeOverlapAs(t, svc, "proj-a", "chat-1", "job-a", "src/shared.go")
		nilOutCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
				ProjectID:        "proj-a",
				WorkerJobID:      "job-b",
				HandoffSessionID: "chat-2",
				HandoffAgentID:   "job-b",
			},
		}
		testutil.FailErr(t, "BeforeWorkerWrite nil out", svc.BeforeWorkerWrite(t.Context(), nilOutCtx, "src/shared.go"))
		svc.AfterWorkerWrite(t.Context(), nilOutCtx, tools.WorkerFileObservationFacts{RelPath: "src/shared.go"})
		if notices := writeOverlapAs(t, svc, "proj-a", "chat-2", "job-b", "src/shared.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantBlocked}) {
			t.Fatalf("write after nil-Out write got %+v, want [%+v]", notices, wantBlocked)
		}
	})

	// 3. Missing project_id is an error when reserving, never a fallback key.
	t.Run("missing_project_id_errors", func(t *testing.T) {
		svc, _ := newOverlapTestFixture(t)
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

	// 4. Multi-root touches key by (rootID, exactPath): x.go in A overlaps @A/x.go
	//    from B, while x.go in A does not overlap x.go in B.
	t.Run("multi_root_same_and_distinct_folders", func(t *testing.T) {
		svc, _ := newOverlapTestFixture(t)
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
				Source:  tools.InvocationSource{Roots: roots, ActiveRootID: activeRootID},
				Effects: tools.InvocationEffects{Out: out},
			}
			testutil.FailErr(t, "BeforeWorkerWrite "+jobID+" "+relPath, svc.BeforeWorkerWrite(t.Context(), tctx, relPath))
			root := activeRootID
			if relPath == "@A/x.go" {
				root, relPath = "root-a", "x.go"
			}
			svc.AfterWorkerWrite(t.Context(), tctx, tools.WorkerFileObservationFacts{RootID: root, RelPath: relPath})
			return out.Facts.RecordOutcomeNotices
		}

		if notices := writeInRoot("chat-1", "job-a", "root-a", "x.go"); len(notices) != 0 {
			t.Fatalf("chat-1 x.go in A notices = %+v, want none", notices)
		}
		if notices := writeInRoot("chat-2", "job-b", "root-b", "y.go"); len(notices) != 0 {
			t.Fatalf("chat-2 y.go in B notices = %+v, want none", notices)
		}
		wantAtA := guidance.RecordOutcomeNotice{
			Relation: string(recordrelations.PathReservations),
			RowID:    "@A/x.go",
			Outcome:  "overlap_reserved",
		}
		if notices := writeInRoot("chat-2", "job-b", "root-b", "@A/x.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantAtA}) {
			t.Fatalf("chat-2 @A/x.go notices = %+v, want [%+v]", notices, wantAtA)
		}

		touchOnly := New(nil, nil, nil)
		writeTouch := func(jobID, activeRootID, relPath string) []guidance.RecordOutcomeNotice {
			out := &tools.ToolInvocationOut{}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{ProjectID: "proj-a", WorkerJobID: jobID},
				Source:   tools.InvocationSource{Roots: roots, ActiveRootID: activeRootID},
				Effects:  tools.InvocationEffects{Out: out},
			}
			testutil.FailErr(t, "touch "+jobID, touchOnly.BeforeWorkerWrite(t.Context(), tctx, relPath))
			touchOnly.Touches.reserve(jobID, relPath, "")
			touchOnly.AfterWorkerWrite(t.Context(), tctx, tools.WorkerFileObservationFacts{RootID: activeRootID, RelPath: relPath})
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
