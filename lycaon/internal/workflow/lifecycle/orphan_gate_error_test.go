package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReconcileOrphanedRunsProtectsOnLateGateReadErrorsAndControls(t *testing.T) {
	cases := []struct {
		name           string
		wakeOwed       bool
		turnBlocked    bool
		turnBlockedErr error
		obligationHeld bool
		obligationErr  error
		wantStatus     api.WorkflowRunStatus
	}{
		{
			name:           "HostTurnBlocked error leaves run intact without teardown",
			wakeOwed:       true,
			turnBlockedErr: errors.New("turn blocker store unavailable"),
			wantStatus:     api.WorkflowRunStatusRunning,
		},
		{
			name:          "HostObligationHeld error leaves run intact without teardown",
			wakeOwed:      false,
			obligationErr: errors.New("obligation store unavailable"),
			wantStatus:    api.WorkflowRunStatusRunning,
		},
		{
			name:           "known unowed without hold interrupts orphan",
			wakeOwed:       false,
			turnBlocked:    false,
			obligationHeld: false,
			wantStatus:     api.WorkflowRunStatusInterrupted,
		},
		{
			name:           "blocked owed without hold interrupts orphan",
			wakeOwed:       true,
			turnBlocked:    true,
			obligationHeld: false,
			wantStatus:     api.WorkflowRunStatusInterrupted,
		},
		{
			name:           "blocked owed with hold preserves run",
			wakeOwed:       true,
			turnBlocked:    true,
			obligationHeld: true,
			wantStatus:     api.WorkflowRunStatusRunning,
		},
		{
			name:           "unblocked owed without hold preserves run",
			wakeOwed:       true,
			turnBlocked:    false,
			obligationHeld: false,
			wantStatus:     api.WorkflowRunStatusRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, sessStore, _, _ := testManagerWithRegistry(t)
			ctx := t.Context()
			sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			old := time.Now().UTC().Add(-time.Hour)
			run := &api.WorkflowRun{
				ID:              "run-orphan-gate",
				SessionID:       sess.ID,
				WorkflowID:      "plan",
				WorkflowVersion: "1.0.1",
				Status:          api.WorkflowRunStatusRunning,
				CurrentPhase:    "research",
				Revision:        1,
				CreatedAt:       old,
				UpdatedAt:       old,
			}
			vars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
				EntryID:  run.Revision,
				Kind:     runstate.PhaseWakeEntry,
				Phase:    run.CurrentPhase,
				WakeOwed: tc.wakeOwed,
			})
			testutil.FailErr(t, "create run", runstatetest.Start(ctx, mgr.Store, run, sess.WorkspacePath, vars))

			mgr.Recovery.Busy = func(context.Context, string) bool { return false }
			mgr.Recovery.Before = time.Now().UTC()
			mgr.Children.HostTurnBlocked = func(context.Context, string) (bool, error) {
				if tc.turnBlockedErr != nil {
					return false, tc.turnBlockedErr
				}
				return tc.turnBlocked, nil
			}
			mgr.Children.HostObligationHeld = func(context.Context, string) (bool, error) {
				if tc.obligationErr != nil {
					return false, tc.obligationErr
				}
				return tc.obligationHeld, nil
			}

			testutil.FailErr(t, "ReconcileOrphanedRuns", mgr.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))

			got, err := mgr.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "get run", err)
			if got.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", got.Status, tc.wantStatus)
			}
			if tc.wantStatus == api.WorkflowRunStatusRunning && got.EndMessageID != "" {
				t.Fatalf("intact run unexpectedly recorded end boundary %q", got.EndMessageID)
			}
			if tc.wantStatus == api.WorkflowRunStatusInterrupted && got.EndMessageID == "" {
				t.Fatalf("interrupted run did not record end boundary")
			}
		})
	}
}

type failingManifestRuns struct {
	runstate.RunsRepository
	err error
}

func (r failingManifestRuns) RunManifest(context.Context, string) (string, error) {
	return "", r.err
}

type noopRecoveryReports struct{}

func (noopRecoveryReports) RecoverReportDelivery(context.Context, *api.WorkflowRun) (bool, error) {
	return false, nil
}

func TestReconcileOrphanedRunsUnreadableManifestDoesNotTearDown(t *testing.T) {
	mgr, sessStore, _, _ := testManagerWithRegistry(t)
	ctx := t.Context()
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	old := time.Now().UTC().Add(-time.Hour)
	run := &api.WorkflowRun{
		ID:              "run-unreadable-manifest",
		SessionID:       sess.ID,
		WorkflowID:      "plan",
		WorkflowVersion: "1.0.1",
		Status:          api.WorkflowRunStatusRunning,
		CurrentPhase:    "research",
		Revision:        1,
		CreatedAt:       old,
		UpdatedAt:       old,
	}
	testutil.FailErr(t, "create run", runstatetest.Start(ctx, mgr.Store, run, sess.WorkspacePath, nil))

	mgr.Recovery.Busy = func(context.Context, string) bool { return false }
	mgr.Recovery.Before = time.Now().UTC()
	mgr.Recovery.Reports = noopRecoveryReports{}
	mgr.Resolver.Runs = failingManifestRuns{
		RunsRepository: mgr.Store.Runs,
		err:            errors.New("manifest store temporarily unavailable"),
	}

	testutil.FailErr(t, "ReconcileOrphanedRuns", mgr.Recovery.ReconcileOrphanedRuns(ctx, sess.ID))

	got, err := mgr.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "get run", err)
	if got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("status = %q, want running when manifest is unreadable", got.Status)
	}
}
