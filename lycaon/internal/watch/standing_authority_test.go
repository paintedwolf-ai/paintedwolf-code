package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStandingMutationAuthority(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "Review", Prompt: "Check", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}}})
	testutil.FailErr(t, "create", err)
	for _, state := range []State{StateEnabled, StatePaused, StateDisabled, StateCompleted} {
		_, err = h.db.ExecContext(ctx, `UPDATE watch_registrations SET state=? WHERE watch_id=?`, state, sw.WatchID)
		testutil.FailErr(t, "set basis", err)
		for _, review := range []struct {
			actor    string
			revision int
		}{{"other", sw.Revision}, {h.ownerID, 0}, {h.ownerID, sw.Revision + 1}, {h.ownerID, sw.Revision}} {
			a, r := review.actor, review.revision
			valid := a == h.ownerID && r == sw.Revision
			reject := func(action string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s unexpectedly accepted, state=%s review=%+v", action, state, review)
				}
			}
			if !valid || state != StateEnabled {
				_, err = h.engine.Pause(ctx, a, h.projectID, sw.WatchID, r)
				reject("pause", err)
			}
			if !valid || state != StatePaused {
				_, err = h.engine.Resume(ctx, a, h.projectID, sw.WatchID, r)
				reject("resume", err)
			}
			if !valid || state == StateDisabled || state == StateCompleted {
				_, err = h.engine.RunNow(ctx, a, h.projectID, sw.WatchID, r)
				reject("run", err)
			}
			if !valid || state == StateCompleted {
				_, err = h.engine.Update(ctx, a, h.projectID, sw.WatchID, r, StandingWatchPatch{Prompt: ww07PtrStr("changed")})
				reject("update", err)
			}
			if !valid || state != StateDisabled {
				_, err = h.engine.Update(ctx, a, h.projectID, sw.WatchID, r, StandingWatchPatch{Enable: true})
				reject("takeover", err)
			}
			if !valid {
				reject("delete", h.engine.Delete(ctx, a, h.projectID, sw.WatchID, r))
			}
			got, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
			testutil.FailErr(t, "read back", err)
			if got.State != state || got.Revision != sw.Revision || got.Prompt != sw.Prompt || len(h.dispatched) != 0 {
				t.Fatalf("refusal changed state: %+v", got)
			}
		}
	}
	testutil.FailErr(t, "owner deletes completed", h.engine.Delete(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision))
}

func TestStandingRootIdentity(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	input := StandingWatchInput{ProjectID: h.projectID, Name: "Review", Prompt: "Check", Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "@repo", Path: "watched.txt"}}}
	sw, err := h.engine.Create(ctx, h.ownerID, input)
	testutil.FailErr(t, "create by label", err)
	if sw.Conditions[0].Root != h.rootID {
		t.Fatalf("binding=%+v", sw.Conditions)
	}
	_, err = h.db.ExecContext(ctx, `UPDATE project_roots SET label='new-name' WHERE id=?`, h.rootID)
	testutil.FailErr(t, "rename", err)
	h.restartStore(ctx)
	updated, err := h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision, StandingWatchPatch{Prompt: ww07PtrStr("new")})
	testutil.FailErr(t, "reuse renamed root", err)
	if updated.Conditions[0].Root != h.rootID {
		t.Fatal("rename changed identity")
	}
	other := testdbseed.InsertProjectRootWithID(t, h.db, h.projectID, "other", t.TempDir())
	_, err = h.db.ExecContext(ctx, `UPDATE project_roots SET label=? WHERE id=?`, h.rootID, other)
	testutil.FailErr(t, "colliding label", err)
	input.Name = "Collision"
	input.Conditions[0].Root = h.rootID
	var invalid *ValidationError
	if _, err = h.engine.Create(ctx, h.ownerID, input); !errors.As(err, &invalid) {
		t.Fatalf("ambiguous selector: %v", err)
	}
	_, err = h.db.ExecContext(ctx, `DELETE FROM project_roots WHERE id=?`, h.rootID)
	testutil.FailErr(t, "detach", err)
	testutil.FailErr(t, "invalidate", h.store.NotifyWorkspaceChange(ctx, h.projectID, ""))
	got, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
	testutil.FailErr(t, "read paused", err)
	if got.State != StatePaused || got.StateReason != "source_unavailable" || len(h.dispatched) != 0 || len(h.notices) != 1 || h.notices[0].Code != NoticeStandingWatchPaused {
		t.Fatalf("lost source=%+v notices=%+v", got, h.notices)
	}
	if _, err = h.engine.Resume(ctx, h.ownerID, h.projectID, sw.WatchID, got.Revision); err == nil {
		t.Fatal("resumed detached root")
	}
	if _, err = h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, got.Revision, StandingWatchPatch{Prompt: ww07PtrStr("rebound")}); err == nil {
		t.Fatal("saved ID reused as label")
	}
	_, err = h.db.ExecContext(ctx, `DELETE FROM project_roots WHERE id=?`, other)
	testutil.FailErr(t, "remove final folder", err)
	if _, err = h.engine.Create(ctx, h.ownerID, input); !errors.As(err, &invalid) {
		t.Fatalf("no roots: %v", err)
	}
}

func TestStandingReplacementRequiresReviewedDisabledBasis(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "Review", Prompt: "Check", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}}})
	testutil.FailErr(t, "create", err)
	source, err := h.store.Register(ctx, RegisterRequest{Owner: Owner{ProjectID: h.projectID, SessionID: "chat-1"}, Standing: &StandingDraft{Name: "Replace", Prompt: "summarize", Replaces: sw.WatchID}, Conditions: []awaitstore.Condition{{Kind: "timer", DelayMS: 60000}}})
	testutil.FailErr(t, "proposal", err)
	_, err = h.db.ExecContext(ctx, `UPDATE watch_registrations SET state='disabled' WHERE watch_id=?`, sw.WatchID)
	testutil.FailErr(t, "disable", err)
	yes, no := true, false
	keep := func(enable *bool, rev int) (StandingWatch, error) {
		got, _, err := h.engine.KeepAgentWatch(ctx, h.ownerID, "chat-1", source.Handle, StandingWatchInput{Enable: enable}, rev)
		return got, err
	}
	for _, tc := range []struct {
		enable *bool
		rev    int
	}{{nil, sw.Revision}, {&no, sw.Revision}, {&yes, 0}, {&yes, sw.Revision + 1}} {
		if _, err = keep(tc.enable, tc.rev); err == nil {
			t.Fatalf("invalid takeover accepted %+v", tc)
		}
		if _, err = loadAgentWatchForKeep(ctx, h.store, "chat-1", source.Handle); err != nil {
			t.Fatalf("source consumed: %v", err)
		}
	}
	result, err := keep(&yes, sw.Revision)
	testutil.FailErr(t, "acknowledged takeover", err)
	if result.State != StateEnabled || result.Revision != sw.Revision+1 || result.WatchID != sw.WatchID {
		t.Fatalf("takeover=%+v", result)
	}
	if _, err = h.engine.Update(ctx, h.ownerID, h.projectID, sw.WatchID, result.Revision, StandingWatchPatch{Enable: true}); err == nil {
		t.Fatal("duplicate takeover succeeded")
	}
}

func TestStandingSourceGrantIdentity(t *testing.T) {
	dir := t.TempDir()
	selected := WatchRootGrant{RootID: "selected", Label: "docs", Path: dir, BranchID: "branch", PrivateBranch: true}
	other := WatchRootGrant{RootID: "other", Label: "lib", Path: dir, BranchID: "branch", PrivateBranch: true}
	saved := Authority{Roots: []WatchRootGrant{selected, other}}
	source := awaitstore.Condition{Kind: "git_ref", Root: selected.RootID, Ref: "HEAD"}
	for _, grant := range []WatchRootGrant{other, {RootID: selected.RootID, Path: dir, BranchID: "changed", PrivateBranch: true}, {RootID: selected.RootID, Path: dir, BranchID: "branch"}} {
		current := Authority{Roots: []WatchRootGrant{grant}}
		if current.Covers(saved, []awaitstore.Condition{source}, nil) || current.Covers(saved, nil, &source) {
			t.Fatalf("grant %+v incorrectly covered %+v", grant, selected)
		}
	}
}

func TestStandingRevokedDuringCaptureAndWake(t *testing.T) {
	ctx := t.Context()
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	conditions := []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "watched.txt"}}
	remove := func() {
		t.Helper()
		_, err := h.db.ExecContext(ctx, "DELETE FROM project_roots WHERE id=?", h.rootID)
		testutil.FailErr(t, "detach selected root", err)
	}
	callbacks := h.engine.callbacks()
	callbacks.ModelPriceCheck = func(context.Context, string, string) (bool, error) { remove(); return true, nil }
	h.engine.SetCallbacks(callbacks)
	_, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "Capture", Prompt: "Review", Conditions: conditions})
	var invalid *ValidationError
	if !errors.As(err, &invalid) {
		t.Fatalf("stale capture accepted: %v", err)
	}
	list, err := h.engine.List(ctx, h.projectID, true)
	testutil.FailErr(t, "list captures", err)
	if len(list) != 0 {
		t.Fatal("stale capture persisted")
	}
	testdbseed.InsertProjectRootWithID(t, h.db, h.projectID, h.rootID, h.rootDir)
	auth, err := ProjectAuthority(ctx, h.db, h.projectID)
	testutil.FailErr(t, "source grants", err)
	conditions[0].Root = h.rootID
	owner := Owner{ProjectID: h.projectID, SessionID: "chat-1"}
	agent, err := h.store.Register(ctx, RegisterRequest{Owner: owner, Conditions: conditions, Delivery: DeliveryWake, Repeat: true, Authority: auth})
	testutil.FailErr(t, "register wake", err)
	testutil.FailErr(t, "change file", os.WriteFile(filepath.Join(h.rootDir, "watched.txt"), []byte("review change"), 0600))
	testutil.FailErr(t, "match", h.store.NotifyWorkspaceChange(ctx, h.projectID, ""))
	checked := false
	admitted, err := TryScheduleAmbientWake(ctx, h.store, owner.SessionID, AmbientWakeGate{
		WorkflowAdmit: func(context.Context, string) (bool, bool) { checked = true; remove(); return true, true },
		DispatchTurn: func(ctx context.Context, _, _, _ string, a *sessionstore.SubmissionAdmission) error {
			if err := admitTestWake(ctx, h.store, a); err != nil {
				return err
			}
			t.Fatal("revoked source reached a provider turn")
			return nil
		},
	})
	testutil.FailErr(t, "wake after revocation", err)
	view, err := h.store.Inspect(ctx, owner, agent.Handle)
	testutil.FailErr(t, "inspect revoked watch", err)
	if !checked || admitted || view.Outcome != OutcomeSourceLost {
		t.Fatalf("checked=%v admitted=%v outcome=%v", checked, admitted, view.Outcome)
	}
}

// A standing watch records only the authority losses it has a state for; any
// other reason leaves the watch untouched.
func TestStandingSuspensionRefusesReasonsItCannotRecord(t *testing.T) {
	h := newWW07StandingHarness(t, time.Date(2026, 11, 24, 14, 0, 0, 0, time.UTC))
	ctx := t.Context()
	sw, err := h.engine.Create(ctx, h.ownerID, StandingWatchInput{ProjectID: h.projectID, Name: "Review", Prompt: "Check", Conditions: []awaitstore.Condition{{Kind: "timer", EveryMinutes: 30}}})
	testutil.FailErr(t, "create", err)
	for _, reason := range []AuthorityReason{AuthorityReasonJobMismatch, AuthorityReasonSessionUnavailable, ""} {
		if err := suspendStanding(ctx, h.engine, sw, reason); err == nil {
			t.Fatalf("suspension for %q succeeded", reason)
		}
	}
	got, err := h.engine.Get(ctx, h.projectID, sw.WatchID)
	testutil.FailErr(t, "read back", err)
	if got.State != sw.State || got.StateReason != sw.StateReason || got.Revision != sw.Revision || len(h.notices) != 0 {
		t.Fatalf("refused suspension changed the watch: %+v notices=%+v", got, h.notices)
	}
}
