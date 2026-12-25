package workeroutcomes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stoppedResources struct {
	stubSummaryResources
	err error
}

func (r stoppedResources) StopPrograms(context.Context, string) error { return r.err }

// The coordinator learns from the worker's record that a program of it may still
// run, whatever else the worker reports. An unknown failure is no record.
func TestAWorkersRecordNamesAnIncompleteStop(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load policy", err)
	for name, tc := range map[string]struct {
		stop          error
		recorded      bool // by the folder's own record
		named, failed bool
	}{
		"every program ended":     {},
		"a program may be left":   {stop: fmt.Errorf("job 1: %w", exec.ErrStopIncomplete), named: true},
		"a delivery is repeated":  {recorded: true, named: true},
		"the stop did not settle": {stop: context.Canceled, failed: true},
	} {
		for _, status := range []api.WorkerSummaryStatus{api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusFailed, api.WorkerSummaryStatusNeedsDecision} {
			t.Run(name+"/"+string(status), func(t *testing.T) {
				ctx := t.Context()
				data := storetest.New(t, testdbseed.DefaultProjectID)
				parent, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create parent", err)
				child, err := data.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
				testutil.FailErr(t, "create child", err)
				cards := &captureParentCards{}
				summaries := NewSummaries(SummaryPorts{
					SessionStore: data.Sessions, TranscriptStore: stubWorkerTranscript{Transcript: data.Transcript}, EvidenceStore: data.Evidence,
					Limits: stubSummaryLimits{}, Verification: stubSummaryVerification{}, Resources: stoppedResources{err: tc.stop},
					Delivery: stubSummaryDelivery{}, Cards: cards, Digests: NewDigests(),
					Tasks: stubTaskLookup{task: &api.WorkerTask{ID: "job-1", Attempt: 1, WorkspaceRoot: "/fixture/worker-branch"}},
					OverlayStatus: func(_ context.Context, status api.WorkerSummaryStatus, _ *api.WorkerTask) api.WorkerSummaryStatus {
						return status
					},
					OverlayPending: func(context.Context, *api.WorkerTask) bool { return false },
				})
				if status == api.WorkerSummaryStatusNeedsDecision {
					summaries.SetDecisions(stubDecisionLookup{req: api.WorkerDecisionRequest{
						ChildSessionID: child.ID, WorkerID: "job-1", Question: "Which?", Options: []string{"a", "b"},
					}})
				}
				summaries.SetEvaluation(nil, hints, nil)
				summaries.SetProgramsLeft(func(*api.WorkerTask) bool { return tc.recorded })
				heldRoot := ""
				summaries.SetHoldBranch(func(root string) { heldRoot = root })
				_, err = summaries.Append(ctx, parent.ID, SummaryInput{
					JobID: "job-1", Attempt: 1, ChildSessionID: child.ID, AgentType: "implementer", Status: string(status), Summary: "Done.", ReportEvaluated: true,
				})
				if tc.failed {
					if !errors.Is(err, tc.stop) || len(cards.projected) > 0 {
						t.Fatalf("append returned %v and projected %d records", err, len(cards.projected))
					}
					if heldRoot != "" {
						t.Errorf("failed stop held branch %q", heldRoot)
					}
					return
				}
				testutil.FailErr(t, "append", err)
				if (heldRoot != "") != tc.named {
					t.Errorf("held branch = %q, want held: %t", heldRoot, tc.named)
				}
				if len(cards.projected) != 1 {
					t.Fatalf("projected %d records, want 1", len(cards.projected))
				}
				risk, err := summaries.programsLeftRisk(exec.ErrStopIncomplete)
				testutil.FailErr(t, "read the policy", err)
				record, ok := workercompletion.ParseWorkerCompletionEnvelope(cards.projected[0].Envelope)
				if !ok || risk == "" || slices.Contains(record.Report.RemainingRisk, risk) != tc.named {
					t.Errorf("the record's risks are %q, want the programs named: %t", record.Report.RemainingRisk, tc.named)
				}
			})
		}
	}
}
