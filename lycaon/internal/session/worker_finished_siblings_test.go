package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFinishedNoticeCountsOnlyActiveSiblingRounds(t *testing.T) {
	ctx := context.Background()

	type siblingState int
	const (
		siblingNone siblingState = iota
		siblingRunning
		siblingQueued
		siblingFinishedPendingDelivery
		siblingFinishedDeliveredNotTakenUp
	)

	cases := []struct {
		name           string
		sibling        siblingState
		wantActiveText string
	}{
		{
			name:           "finishing worker alone",
			sibling:        siblingNone,
			wantActiveText: "",
		},
		{
			name:           "another worker running",
			sibling:        siblingRunning,
			wantActiveText: "One worker round is still active",
		},
		{
			name:           "another worker queued",
			sibling:        siblingQueued,
			wantActiveText: "One worker round is still active",
		},
		{
			name:           "another worker finished pending delivery",
			sibling:        siblingFinishedPendingDelivery,
			wantActiveText: "",
		},
		{
			name:           "another worker finished delivered not taken up",
			sibling:        siblingFinishedDeliveredNotTakenUp,
			wantActiveText: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{
				Posture: api.SessionPostureBuild,
			}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create parent session", err)

			q, qReads := workertest.OnDatabase(t, sessionStore.DB(), 4)
			mgr := session.NewHost(
				sessionStore,
				session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil},
				toolstest.NewRegistry(),
			)
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
				ModuleRoot: testpath.ModuleRoot(),
			}))
			mgr.SetWorkerQueue(qReads, q, q.Branches)
			mgr.SetWorkerResultNotices(func(_ context.Context, jobID string) (*anchor.FinishedWorker, int, error) {
				return &anchor.FinishedWorker{
					Worker:       "implementer-" + jobID,
					ResultHandle: "res-" + jobID,
					LegStatus:    string(api.CompletionLegStatusComplete),
					Disposition:  "none",
				}, 1, nil
			})

			enqueue := func(brief string) string {
				t.Helper()
				id, err := q.Enqueue(ctx, api.WorkerTask{
					ParentSessionID: parent.ID,
					ProjectID:       testdbseed.DefaultProjectID,
					WorkspacePath:   dir,
					AgentType:       "implementer",
					Prompt:          "work: " + brief,
					Brief:           brief,
					Status:          api.WorkerStatusPending,
					Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
				})
				testutil.FailErr(t, "enqueue "+brief, err)
				return id
			}

			claimNext := func(label string) *api.WorkerTask {
				t.Helper()
				claimed, err := q.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "test-claimer"})
				testutil.FailErr(t, "claim "+label, err)
				if claimed == nil {
					t.Fatalf("claim %s returned nil", label)
				}
				return claimed
			}

			complete := func(label string, claimed *api.WorkerTask) {
				t.Helper()
				committed, err := q.Complete(ctx, claimed, api.WorkerResult{
					Status:  string(api.WorkerSummaryStatusComplete),
					Summary: label + " finished",
				})
				testutil.FailErr(t, "complete "+label, err)
				if !committed {
					t.Fatalf("complete %s did not commit", label)
				}
			}

			finishingID := enqueue("finishing")
			finishingClaim := claimNext("finishing")
			if finishingClaim.ID != finishingID {
				t.Fatalf("claimed %q, want finishing %q", finishingClaim.ID, finishingID)
			}

			switch tc.sibling {
			case siblingNone:
			case siblingRunning:
				sibID := enqueue("running-sibling")
				sibClaim := claimNext("running-sibling")
				if sibClaim.ID != sibID {
					t.Fatalf("claimed %q, want sibling %q", sibClaim.ID, sibID)
				}
			case siblingQueued:
				_ = enqueue("queued-sibling")
			case siblingFinishedPendingDelivery:
				sibID := enqueue("finished-sibling")
				sibClaim := claimNext("finished-sibling")
				if sibClaim.ID != sibID {
					t.Fatalf("claimed %q, want sibling %q", sibClaim.ID, sibID)
				}
				complete("finished-sibling", sibClaim)
			case siblingFinishedDeliveredNotTakenUp:
				sibID := enqueue("finished-delivered-sibling")
				sibClaim := claimNext("finished-delivered-sibling")
				if sibClaim.ID != sibID {
					t.Fatalf("claimed %q, want sibling %q", sibClaim.ID, sibID)
				}
				complete("finished-delivered-sibling", sibClaim)
				testutil.FailErr(t, "mark sibling delivered", q.MarkOutcomeDelivered(ctx, sibID))
				testutil.FailErr(t, "deliver sibling notice", mgr.Coordinator.Guidance.DeliverPending(ctx, parent.ID, nil))
			}

			complete("finishing", finishingClaim)

			testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, parent.ID, nil))

			msgs, err := sessionStore.Transcript.GetMessages(ctx, parent.ID)
			testutil.FailErr(t, "get transcript", err)

			var notices []api.Message
			var finishingNotice *api.Message
			for i := range msgs {
				if msgs[i].HostSignalID != anchor.WorkerTaskFinished.String() {
					continue
				}
				notices = append(notices, msgs[i])
				if msgs[i].WorkerID == finishingID {
					finishingNotice = &msgs[i]
				}
			}
			if finishingNotice == nil {
				t.Fatalf("missing %s notice for job %s; transcript=%+v", anchor.WorkerTaskFinished, finishingID, msgs)
			}

			if tc.wantActiveText == "" {
				if tc.sibling == siblingFinishedPendingDelivery {
					for _, m := range notices {
						if strings.Contains(m.Content, "still active") {
							t.Fatalf("notice for job %s falsely claimed an active worker round:\n%s", m.WorkerID, m.Content)
						}
					}
					return
				}
				if strings.Contains(finishingNotice.Content, "still active") {
					t.Fatalf("notice falsely claimed an active worker round:\n%s", finishingNotice.Content)
				}
				return
			}
			if !strings.Contains(finishingNotice.Content, tc.wantActiveText) {
				t.Fatalf("notice missing %q:\n%s", tc.wantActiveText, finishingNotice.Content)
			}
		})
	}
}
