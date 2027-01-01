package hitl_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestManagerContentApplyCommitsHostComposedBytes(t *testing.T) {
	before := "one\nkeep a\nkeep b\nthree\n"
	after := "ONE\nkeep a\nkeep b\nTHREE\n"
	cases := []struct {
		name        string
		buildReq    func(hunks []api.ContentApplyHunk) *hitl.ContentApplyResolve
		divergent   *hitl.ContentApplyResolve
		wantStatus  api.CheckpointStatus
		wantOutcome authzcontext.EventOutcome
		wantFinal   string
	}{
		{
			name: "approve_whole",
			buildReq: func([]api.ContentApplyHunk) *hitl.ContentApplyResolve {
				return &hitl.ContentApplyResolve{Decision: api.ContentApplyApprove}
			},
			divergent:   &hitl.ContentApplyResolve{Decision: api.ContentApplyReject},
			wantStatus:  api.CheckpointStatusApproved,
			wantOutcome: authzcontext.EventOutcomeAllowed,
			wantFinal:   after,
		},
		{
			name: "approve_partial",
			buildReq: func(hunks []api.ContentApplyHunk) *hitl.ContentApplyResolve {
				return &hitl.ContentApplyResolve{
					Decision:      api.ContentApplyApprovePartial,
					ApprovedHunks: []string{hunks[1].ID},
				}
			},
			divergent:   &hitl.ContentApplyResolve{Decision: api.ContentApplyReject},
			wantStatus:  api.CheckpointStatusApproved,
			wantOutcome: authzcontext.EventOutcomeAllowed,
			wantFinal:   "one\nkeep a\nkeep b\nTHREE\n",
		},
		{
			name: "reject",
			buildReq: func([]api.ContentApplyHunk) *hitl.ContentApplyResolve {
				return &hitl.ContentApplyResolve{Decision: api.ContentApplyReject, Guidance: "keep original"}
			},
			divergent:   &hitl.ContentApplyResolve{Decision: api.ContentApplyApprove},
			wantStatus:  api.CheckpointStatusRejected,
			wantOutcome: authzcontext.EventOutcomeDenied,
			wantFinal:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "hitl-content-apply-"+tc.name+".db")
			ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
			sessionID := "sess-content-apply-" + tc.name
			insertSession(t, sqlDB, sessionID)

			hub := events.NewMemoryHub()
			pub := &events.Publisher{Hub: hub}
			mgr := hitl.NewCheckpoints(
				hitl.NewSQLStore(sqlDB),
				pub,
				authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(sqlDB)}},
			)
			t.Cleanup(func() { testutil.FailErr(t, "stop checkpoint expiries", mgr.StopExpiryTimers(context.Background())) })

			ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: testdbseed.DefaultProjectID, Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "subscribe checkpoint events", err)
			defer unsub()

			resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, Kind: api.CheckpointKindContentApply,
				ContentApply: &hitl.ContentApplyPayload{Tool: "edit", ToolCallID: "call-1", Path: "notes.txt", Before: &before, After: after},
			})
			testutil.FailErr(t, "request content_apply", err)
			assertCheckpointEvent(t, ch, resp.CheckpointID, api.CheckpointStatusPending)

			pending, err := mgr.ListPending(ctx, sessionID, nil)
			testutil.FailErr(t, "list content_apply", err)
			if len(pending) != 1 || pending[0].ContentApply == nil || len(pending[0].ContentApply.Hunks) != 2 {
				t.Fatalf("pending content_apply = %+v", pending)
			}

			req := tc.buildReq(pending[0].ContentApply.Hunks)
			resolved, err := mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindContentApply, nil, req)
			testutil.FailErr(t, "resolve content_apply", err)
			if resolved.Status != tc.wantStatus {
				t.Fatalf("resolved status = %q, want %q", resolved.Status, tc.wantStatus)
			}
			if resolved.ContentResult == nil || resolved.ContentResult.Decision != req.Decision || resolved.ContentResult.FinalAfter != tc.wantFinal {
				t.Fatalf("resolved content = %+v, want decision=%q final=%q", resolved.ContentResult, req.Decision, tc.wantFinal)
			}

			loaded, err := mgr.PollCheckpoint(ctx, resp.CheckpointID)
			testutil.FailErr(t, "reload content_apply", err)
			if loaded.Status != tc.wantStatus {
				t.Fatalf("polled status = %q, want %q", loaded.Status, tc.wantStatus)
			}
			if loaded.ContentResult == nil || loaded.ContentResult.Decision != req.Decision || loaded.ContentResult.FinalAfter != tc.wantFinal {
				t.Fatalf("persisted content = %+v, want decision=%q final=%q", loaded.ContentResult, req.Decision, tc.wantFinal)
			}

			assertCheckpointEvent(t, ch, resp.CheckpointID, tc.wantStatus)

			decisions := eventsByAction(sessionEvents(t, sqlDB, sessionID), authzcontext.EventActionContentApplyResolved)
			if len(decisions) != 1 || decisions[0].Outcome != tc.wantOutcome || decisions[0].ResolvedBy != authzcontext.ResolvedByHuman || decisions[0].ResolverPersonID == "" {
				t.Fatalf("content_apply_resolved rows = %+v, want outcome=%q resolved_by=%q with resolver person", decisions, tc.wantOutcome, authzcontext.ResolvedByHuman)
			}
			var detail authzcontext.EventDetail
			testutil.FailErr(t, "decode content_apply_resolved detail", json.Unmarshal([]byte(decisions[0].DetailJSON), &detail))
			if detail.ContentDecision != string(req.Decision) {
				t.Fatalf("content_apply_resolved content_decision = %q, want %q", detail.ContentDecision, req.Decision)
			}

			// Matching replay returns the committed response without recording a second decision.
			replayed, err := mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindContentApply, nil, req)
			testutil.FailErr(t, "replay content_apply", err)
			if replayed.Status != tc.wantStatus || replayed.ContentResult == nil || replayed.ContentResult.FinalAfter != tc.wantFinal {
				t.Fatalf("replayed response = %+v", replayed)
			}
			if again := eventsByAction(sessionEvents(t, sqlDB, sessionID), authzcontext.EventActionContentApplyResolved); len(again) != 1 {
				t.Fatalf("replay appended extra ledger decision: %+v", again)
			}

			// Divergent resolution after commit is refused.
			if _, err := mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindContentApply, nil, tc.divergent); !errors.Is(err, hitl.ErrCheckpointNotPending) {
				t.Fatalf("divergent resolve err = %v, want ErrCheckpointNotPending", err)
			}
		})
	}
}

func TestManagerContentApplyUnknownHunkStaysPending(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindContentApply,
		ContentApply: &hitl.ContentApplyPayload{Tool: "write", Path: "notes.txt", After: "after"},
	})
	testutil.FailErr(t, "request content_apply", err)
	_, err = mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: api.ContentApplyApprovePartial, ApprovedHunks: []string{"client-invented"},
	})
	if !errors.Is(err, hitl.ErrContentApplyHunkNotFound) {
		t.Fatalf("resolve err = %v", err)
	}
	loaded, err := mgr.PollCheckpoint(ctx, resp.CheckpointID)
	testutil.FailErr(t, "reload content_apply", err)
	if loaded.Status != api.CheckpointStatusPending {
		t.Fatalf("status = %q, want pending", loaded.Status)
	}
}

func TestManagerContentApplyRejectsSkipOnWorkflowReview(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindContentApply,
		ContentApply: &hitl.ContentApplyPayload{Tool: "write", Path: "notes.txt", After: "after", Workflow: "release"},
	})
	testutil.FailErr(t, "request workflow content_apply", err)
	_, err = mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: api.ContentApplyApprove, SkipReview: api.ContentReviewSkipDay,
	})
	if !errors.Is(err, hitl.ErrContentApplySelectionInvalid) {
		t.Fatalf("resolve err = %v, want ErrContentApplySelectionInvalid", err)
	}
	loaded, err := mgr.PollCheckpoint(ctx, resp.CheckpointID)
	testutil.FailErr(t, "reload workflow content_apply", err)
	if loaded.Status != api.CheckpointStatusPending {
		t.Fatalf("status = %q, want pending", loaded.Status)
	}
}

// A folding volume takes the composed and the decomposed form of a letter for
// one name, as it does letter case.
func TestSkippedFileIsTheOneTheVolumeOpens(t *testing.T) {
	skip := hitl.ContentReviewTarget{RootID: "root", Path: "notes/Caf\u00e9.md"}
	for path, want := range map[string]struct{ folding, exact bool }{
		"notes/Caf\u00e9.md":  {true, true},
		"notes/cafe\u0301.md": {true, false},
		"notes/cafe.md":       {false, false},
	} {
		other := hitl.ContentReviewTarget{RootID: "root", Path: path}
		if skip.Same(other, true) != want.folding || skip.Same(other, false) != want.exact {
			t.Errorf("%q is the skipped file: want %+v", path, want)
		}
	}
}
