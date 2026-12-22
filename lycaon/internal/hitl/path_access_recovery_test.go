//go:build darwin || linux

package hitl_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAfterRefusalPathAccessAllowsExplicitAncestorSelectionAndCancellation(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	tempParent := filepath.Join(base, "TemporaryItems")
	testutil.FailErr(t, "mkdir tempParent", os.Mkdir(tempParent, 0o700))
	leaf := filepath.Join(tempParent, "xcode-leaf")

	subj, err := pathgrant.BoundaryRefusalSubject(leaf, pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject", err)
	creations, err := hitl.ApprovedCreationsForSubject(subj)
	testutil.FailErr(t, "ApprovedCreationsForSubject", err)
	identities, err := hitl.CapturePathIdentities(subj)
	testutil.FailErr(t, "CapturePathIdentities", err)

	t.Run("explicit valid ancestor selection drops disappeared leaf creation", func(t *testing.T) {
		sqlDB, mgr, sessionID := newTestManager(t)
		ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
		insertSession(t, sqlDB, sessionID)
		installer := &spyPathInstaller{}
		mgr.Authority.SetApprovalAuthorityInstaller(installer)

		action := testPathAction(sessionID, t.TempDir())
		plan, err := hitl.PathAccessPlan(
			[]pathgrant.Subject{subj},
			action,
			hitl.WithPathCreations(subj.Path, creations),
			hitl.WithPathIdentities(subj.Path, identities),
			hitl.WithPathAfterRefusal(true),
		)
		testutil.FailErr(t, "PathAccessPlan", err)

		resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID:      sessionID,
			Kind:           api.CheckpointKindToolApproval,
			Title:          plan.Subject.Title,
			ToolCallID:     "call-recovery-ancestor",
			ProjectID:      action.Scope.ProjectID,
			Type:           hitl.DecisionTypeApprove,
			ProposedAction: &action,
			ApprovalPlan:   plan,
		})
		testutil.FailErr(t, "RequestCheckpoint", err)

		// Rung 2 selects `base` (two levels above `leaf`: 0=leaf, 1=tempParent, 2=base).
		_, err = mgr.Authority.ResolveApprovalOptionBy(
			ctx, sessionID, resp.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{2}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 2", err)
		if len(installer.installed) != 1 {
			t.Fatalf("installed count = %d, want 1", len(installer.installed))
		}
		delta := installer.installed[0].Authority[0]
		if delta.Grant.Predicate.Path.Path != base || !delta.Grant.Predicate.Path.Tree {
			t.Fatalf("installed grant path = %+v, want {Path:%q Tree:true}", delta.Grant.Predicate.Path, base)
		}
		if len(delta.CreateDirectories) != 0 {
			t.Fatalf("after-refusal ancestor selection retained leaf CreateDirectories: %+v", delta.CreateDirectories)
		}
		if delta.CheckedPathIdentities[base] == "" {
			t.Fatalf("selected ancestor lost checked path identity: %+v", delta.CheckedPathIdentities)
		}
	})

	t.Run("canceled checkpoint installs no grant", func(t *testing.T) {
		sqlDB, mgr, sessionID := newTestManager(t)
		ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
		insertSession(t, sqlDB, sessionID)
		installer := &spyPathInstaller{}
		mgr.Authority.SetApprovalAuthorityInstaller(installer)

		action := testPathAction(sessionID, t.TempDir())
		plan, err := hitl.PathAccessPlan(
			[]pathgrant.Subject{subj},
			action,
			hitl.WithPathCreations(subj.Path, creations),
			hitl.WithPathIdentities(subj.Path, identities),
			hitl.WithPathAfterRefusal(true),
		)
		testutil.FailErr(t, "PathAccessPlan", err)

		resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID:      sessionID,
			Kind:           api.CheckpointKindToolApproval,
			Title:          plan.Subject.Title,
			ToolCallID:     "call-recovery-cancel",
			ProjectID:      action.Scope.ProjectID,
			Type:           hitl.DecisionTypeApprove,
			ProposedAction: &action,
			ApprovalPlan:   plan,
		})
		testutil.FailErr(t, "RequestCheckpoint", err)

		rejected, err := mgr.ResolveCheckpoint(ctx, sessionID, resp.CheckpointID, api.CheckpointKindToolApproval, &hitl.DecisionResult{
			Approved: false,
			Comments: "Temporary folder disappeared",
		}, nil)
		testutil.FailErr(t, "ResolveCheckpoint reject", err)
		if rejected.Status != hitl.DecisionStatusRejected {
			t.Fatalf("status = %q, want rejected", rejected.Status)
		}
		if len(installer.installed) != 0 {
			t.Fatalf("canceled checkpoint installed %d grants, want 0", len(installer.installed))
		}
	})
}

func TestPathAccessOfferEligibilityAndNonRefusalCreationRetention(t *testing.T) {
	base := pathgrant.Canonical(t.TempDir())
	tempParent := filepath.Join(base, "TemporaryItems")
	testutil.FailErr(t, "mkdir tempParent", os.Mkdir(tempParent, 0o700))
	leaf := filepath.Join(tempParent, "xcode-leaf")

	subj, err := pathgrant.BoundaryRefusalSubject(leaf, pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject", err)
	creations, err := hitl.ApprovedCreationsForSubject(subj)
	testutil.FailErr(t, "ApprovedCreationsForSubject", err)
	identities, err := hitl.CapturePathIdentities(subj)
	testutil.FailErr(t, "CapturePathIdentities", err)

	t.Run("pre-spawn ancestor widening drops descendant creations while rung 0 retains them", func(t *testing.T) {
		sqlDB, mgr, sessionID := newTestManager(t)
		ctx := testdbseed.OwnerCaller(t, t.Context(), sqlDB)
		insertSession(t, sqlDB, sessionID)
		installer := &spyPathInstaller{}
		mgr.Authority.SetApprovalAuthorityInstaller(installer)

		action := testPathAction(sessionID, t.TempDir())
		plan, err := hitl.PathAccessPlan(
			[]pathgrant.Subject{subj},
			action,
			hitl.WithPathCreations(subj.Path, creations),
			hitl.WithPathIdentities(subj.Path, identities),
		)
		testutil.FailErr(t, "PathAccessPlan", err)

		resp, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID:      sessionID,
			Kind:           api.CheckpointKindToolApproval,
			Title:          plan.Subject.Title,
			ToolCallID:     "call-pre-spawn-widen",
			ProjectID:      action.Scope.ProjectID,
			Type:           hitl.DecisionTypeApprove,
			ProposedAction: &action,
			ApprovalPlan:   plan,
		})
		testutil.FailErr(t, "RequestCheckpoint widen", err)
		_, err = mgr.Authority.ResolveApprovalOptionBy(
			ctx, sessionID, resp.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{2}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 2", err)
		delta := installer.installed[0].Authority[0]
		if len(delta.CreateDirectories) != 0 {
			t.Fatalf("pre-spawn existing-ancestor selection retained descendant CreateDirectories: %+v", delta.CreateDirectories)
		}
		if !delta.RequireCheckedPathIdentity || delta.CheckedPathIdentities[base] == "" {
			t.Fatalf("pre-spawn existing-ancestor selection missing checked identity for %q: %+v", base, delta)
		}

		respLeaf, err := mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID:      sessionID,
			Kind:           api.CheckpointKindToolApproval,
			Title:          plan.Subject.Title,
			ToolCallID:     "call-pre-spawn-leaf",
			ProjectID:      action.Scope.ProjectID,
			Type:           hitl.DecisionTypeApprove,
			ProposedAction: &action,
			ApprovalPlan:   plan,
		})
		testutil.FailErr(t, "RequestCheckpoint leaf", err)
		_, err = mgr.Authority.ResolveApprovalOptionBy(
			ctx, sessionID, respLeaf.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{0}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 0", err)
		leafDelta := installer.installed[1].Authority[0]
		if len(leafDelta.CreateDirectories) != len(creations) {
			t.Fatalf("pre-spawn rung 0 dropped CreateDirectories: got %d, want %d", len(leafDelta.CreateDirectories), len(creations))
		}
	})

	t.Run("existing directory vs new leaf creation and up-front inaccessible rejection", func(t *testing.T) {
		existingDir := filepath.Join(base, "existing-accessible-dir")
		testutil.FailErr(t, "mkdir existingDir", os.Mkdir(existingDir, 0o700))

		// Existing directory has no Create entries, binds its own identity, and requires checked identity.
		existingSubj, err := pathgrant.BoundaryRefusalSubject(existingDir, pathgrant.AccessWrite, true)
		testutil.FailErr(t, "existing BoundaryRefusalSubject", err)
		if len(existingSubj.Create) != 0 {
			t.Fatalf("existing directory unexpectedly has Create entries: %v", existingSubj.Create)
		}
		existingPlan, err := hitl.PathAccessPlan([]pathgrant.Subject{existingSubj}, testPathAction("chat-e", t.TempDir()))
		testutil.FailErr(t, "existing PathAccessPlan", err)
		chatOpt, ok := existingPlan.Option("path_access_chat")
		if !ok || len(chatOpt.Authority) != 1 {
			t.Fatalf("expected path_access_chat option, got %+v", chatOpt)
		}
		if len(chatOpt.Authority[0].CreateDirectories) != 0 {
			t.Fatalf("existing directory grant should not carry CreateDirectories: %+v", chatOpt.Authority[0].CreateDirectories)
		}
		if !chatOpt.Authority[0].RequireCheckedPathIdentity || chatOpt.Authority[0].CheckedPathIdentities[existingDir] == "" {
			t.Fatalf("existing directory grant missing checked identity: %+v", chatOpt.Authority[0])
		}

		// New leaf under existing parent carries Create entries distinct from existing directory.
		newLeaf := filepath.Join(existingDir, "new-leaf")
		leafSubj, err := pathgrant.BoundaryRefusalSubject(newLeaf, pathgrant.AccessWrite, true)
		testutil.FailErr(t, "leaf BoundaryRefusalSubject", err)
		if len(leafSubj.Create) != 1 || leafSubj.Create[0] != newLeaf {
			t.Fatalf("new leaf Create = %v, want [%q]", leafSubj.Create, newLeaf)
		}

		// Inaccessible ancestor/parent up front refuses to offer unapplicable grant actions.
		locked := filepath.Join(base, "locked-up-front")
		lockedChild := filepath.Join(locked, "child")
		testutil.FailErr(t, "mkdir lockedChild", os.MkdirAll(lockedChild, 0o700))
		testutil.FailErr(t, "chmod locked 0000", os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

		lockedSubj := pathgrant.Subject{
			Path:   lockedChild,
			Access: pathgrant.AccessWrite,
			Folder: true,
			Rungs:  []string{lockedChild, locked, base},
		}
		lockedPlan, err := hitl.PathAccessPlan([]pathgrant.Subject{lockedSubj}, testPathAction("chat-locked", t.TempDir()))
		var pathErr *hitl.PathAccessRecoveryError
		if lockedPlan != nil || !errors.As(err, &pathErr) || pathErr.Reason != hitl.PathRecoveryTargetInaccessible {
			t.Fatalf("inaccessible target PathAccessPlan plan=%+v err=%v, want PathAccessRecoveryError(%q)", lockedPlan, err, hitl.PathRecoveryTargetInaccessible)
		}
	})
}
