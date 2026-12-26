package workerworkspace

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/guidance"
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
	wantNotice := guidance.RecordOutcomeNotice{
		Relation: string(recordrelations.PathReservations),
		RowID:    "src/shared.go",
		Outcome:  "blocked",
	}

	setup := func(t *testing.T) (*Service, *call.SQLManager) {
		t.Helper()
		rawDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "overlap.db"))
		testdbseed.InsertSession(t, rawDB, "chat-1", testdbseed.DefaultProjectID)
		testdbseed.InsertSession(t, rawDB, "chat-2", testdbseed.DefaultProjectID)
		testdbseed.InsertSession(t, rawDB, "other-proj-chat", testdbseed.DefaultProjectID)
		calls := call.NewSQLManager(rawDB, staticSessionProjectDirs{
			"chat-1":          "/proj/a",
			"chat-2":          "/proj/a",
			"other-proj-chat": "/proj/b",
		})
		svc := New(nil, nil, nil)
		svc.SetCalls(calls)
		return svc, calls
	}

	writeAs := func(t *testing.T, svc *Service, sessionID, jobID, relPath string) []guidance.RecordOutcomeNotice {
		t.Helper()
		out := &tools.ToolInvocationOut{}
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{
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
		name           string
		firstSess      string
		firstJob       string
		secondSess     string
		secondJob      string
	}{
		{"same_chat_A_then_B", "chat-1", "job-a", "chat-1", "job-b"},
		{"same_chat_B_then_A", "chat-1", "job-b", "chat-1", "job-a"},
		{"second_chat_A_then_B", "chat-1", "job-a", "chat-2", "job-b"},
		{"second_chat_B_then_A", "chat-2", "job-b", "chat-1", "job-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := setup(t)
			if notices := writeAs(t, svc, tc.firstSess, tc.firstJob, "src/shared.go"); len(notices) != 0 {
				t.Fatalf("first writer got notices %+v, want none", notices)
			}
			// 10 writes by the second writer: notice arrives once on write #1, never again.
			total := 0
			for i := range 10 {
				notices := writeAs(t, svc, tc.secondSess, tc.secondJob, "src/shared.go")
				if i == 0 {
					if !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantNotice}) {
						t.Fatalf("second writer write 0 notices = %+v, want [%+v]", notices, wantNotice)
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
			if notices := writeAs(t, svc, "other-proj-chat", "job-other", "src/shared.go"); len(notices) != 0 {
				t.Fatalf("other project writer got notices %+v, want none", notices)
			}
		})
	}

	// 2. Hold released after first worker changed the file: second worker is
	//    still told once because both changed the file.
	t.Run("hold_released_before_second_write", func(t *testing.T) {
		svc, calls := setup(t)
		if notices := writeAs(t, svc, "chat-1", "job-a", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-a first write notices = %+v, want none", notices)
		}
		testutil.FailErr(t, "release job-a hold", calls.Release(t.Context(), "chat-1", []string{"src/shared.go"}, "job-a"))
		if notices := writeAs(t, svc, "chat-2", "job-b", "src/shared.go"); !slices.Equal(notices, []guidance.RecordOutcomeNotice{wantNotice}) {
			t.Fatalf("job-b write after job-a released hold = %+v, want [%+v]", notices, wantNotice)
		}
		// Repeat write by job-b is not told again.
		if notices := writeAs(t, svc, "chat-2", "job-b", "src/shared.go"); len(notices) != 0 {
			t.Fatalf("job-b second write got repeat notices %+v", notices)
		}
	})
}
