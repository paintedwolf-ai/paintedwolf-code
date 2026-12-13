//go:build darwin || linux

package capabilityadmin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func loadTestCheckpointActions(t *testing.T) *CheckpointActions {
	t.Helper()
	config, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load host notices", err)
	return &CheckpointActions{responses: &httpio.Responder{Notices: usernotice.NewCatalog(config)}}
}

func assertTypedPathUnavailableHTTP(t *testing.T, actions *CheckpointActions, err error, wantReason hitl.PathAccessRecoveryReason) {
	t.Helper()
	rec := httptest.NewRecorder()
	actions.writeCheckpointResolveError(rec, httptest.NewRequest(http.MethodPost, "/v1/sessions/s1/checkpoints/cp1", nil), fmt.Errorf("install approved authority: %w", err))
	if rec.Code != http.StatusConflict {
		t.Fatalf("HTTP status = %d, want 409 Conflict; body=%s", rec.Code, rec.Body.String())
	}
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeApprovalPathUnavailable {
		t.Fatalf("error code = %q, want %q", body.Code, wire.ApiErrorCodeApprovalPathUnavailable)
	}
	if body.Retryable {
		t.Fatalf("approval_path_unavailable should not be retryable: %+v", body)
	}
	if got := body.Details["reason"]; got != string(wantReason) {
		t.Fatalf("details.reason = %v, want %q", got, wantReason)
	}
	if got := body.Details["recovery"]; got != "dismiss_or_select_valid_target" {
		t.Fatalf("details.recovery = %v, want dismiss_or_select_valid_target", got)
	}
	if strings.TrimSpace(body.SuggestedAction) == "" {
		t.Fatalf("expected non-empty suggested_action in error response: %+v", body)
	}
}

func TestPathAccessRecoveryInjectedFilesystemFailures(t *testing.T) {
	actions := loadTestCheckpointActions(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	parentID, err := fspath.EntryIdentity(base)
	testutil.FailErr(t, "identify base", err)
	leaf := filepath.Join(base, "temp-xcode-leaf")

	cases := []struct {
		name       string
		ops        *pathAccessOps
		wantReason hitl.PathAccessRecoveryReason
	}{
		{
			name: "injected parent disappeared",
			ops: &pathAccessOps{
				lstat: func(string) (os.FileInfo, error) { return nil, fs.ErrNotExist },
			},
			wantReason: hitl.PathRecoveryParentMissing,
		},
		{
			name: "injected parent inaccessible",
			ops: &pathAccessOps{
				lstat: func(string) (os.FileInfo, error) { return nil, fs.ErrPermission },
			},
			wantReason: hitl.PathRecoveryParentInaccessible,
		},
		{
			name: "injected parent replaced",
			ops: &pathAccessOps{
				mkdirApproved: func(fseffect.Location, string) (string, func(), error) {
					return "", nil, fseffect.ErrPostcondition
				},
			},
			wantReason: hitl.PathRecoveryParentReplaced,
		},
		{
			name: "injected symlink substituted",
			ops: &pathAccessOps{
				mkdirApproved: func(fseffect.Location, string) (string, func(), error) {
					return "", nil, fseffect.ErrSymlink
				},
			},
			wantReason: hitl.PathRecoverySymlinkSubstituted,
		},
		{
			name: "injected already exists",
			ops: &pathAccessOps{
				mkdirApproved: func(fseffect.Location, string) (string, func(), error) {
					return "", nil, fs.ErrExist
				},
			},
			wantReason: hitl.PathRecoveryAlreadyExists,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, _, writeRT := newPathGateFixture(t)
			inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}, pathOps: tc.ops}
			opt := approvedDirectoryOption(t, base, leaf)
			opt.Authority[0].CreateDirectories[0].ParentIdentity = parentID

			// Repeated submission on the failing target must never persist a grant or create a directory.
			for attempt := range 3 {
				_, installErr := inst.InstallApprovalOption(t.Context(), "cp-inject", opt)
				if installErr == nil {
					t.Fatalf("attempt %d: expected typed recovery error, got nil", attempt)
				}
				var pathErr *hitl.PathAccessRecoveryError
				if !errors.As(installErr, &pathErr) || pathErr.Reason != tc.wantReason {
					t.Fatalf("attempt %d: err = %v, want PathAccessRecoveryError(%q)", attempt, installErr, tc.wantReason)
				}
				assertTypedPathUnavailableHTTP(t, actions, installErr, tc.wantReason)
				if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
					t.Fatalf("attempt %d: partial grant persisted: %v", attempt, roots)
				}
				if _, statErr := os.Lstat(leaf); !os.IsNotExist(statErr) {
					t.Fatalf("attempt %d: leaf directory unexpectedly created: %v", attempt, statErr)
				}
			}
		})
	}
}

func TestPathAccessRecoveryRealOSFixtures(t *testing.T) {
	actions := loadTestCheckpointActions(t)

	t.Run("execute-only ancestor succeeds on valid target and prevents duplicates", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve base", err)
		ancestor := filepath.Join(base, "var-folders-exec-only")
		parent := filepath.Join(ancestor, "TemporaryItems")
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))
		testutil.FailErr(t, "chmod ancestor 0111", os.Chmod(ancestor, 0o111))
		t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })

		leaf := filepath.Join(parent, "xcode-temp-dir")
		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		opt := approvedDirectoryOption(t, parent, leaf)

		undo, err := inst.InstallApprovalOption(t.Context(), "cp-exec-only", opt)
		testutil.FailErr(t, "install under execute-only ancestor", err)
		t.Cleanup(undo)

		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 1 || roots[0] != leaf {
			t.Fatalf("installed roots = %v, want [%q]", roots, leaf)
		}
		// Repeated submission must be idempotent: no duplicate grant or error.
		dupUndo, err := inst.InstallApprovalOption(t.Context(), "cp-exec-only", opt)
		testutil.FailErr(t, "repeat install", err)
		if dupUndo != nil {
			dupUndo()
		}
		if grants := g.ListGrants("chat"); len(grants) != 1 {
			t.Fatalf("grant count after repeat = %d, want 1", len(grants))
		}
	})

	t.Run("disappearing temporary parent fails typed and leaves no partial grant", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve base", err)
		tempParent := filepath.Join(base, "TemporaryItems-ephemeral")
		testutil.FailErr(t, "mkdir temp parent", os.Mkdir(tempParent, 0o700))
		leaf := filepath.Join(tempParent, "xcode-leaf")

		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		opt := approvedDirectoryOption(t, tempParent, leaf)

		// Temporary parent disappears before submission.
		testutil.FailErr(t, "remove temp parent", os.Remove(tempParent))

		for attempt := range 5 {
			_, err := inst.InstallApprovalOption(t.Context(), "cp-gone", opt)
			if err == nil {
				t.Fatalf("attempt %d: expected typed recovery error, got nil", attempt)
			}
			assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryParentMissing)
			if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
				t.Fatalf("attempt %d: partial grant persisted: %v", attempt, roots)
			}
		}
	})

	t.Run("existing target replaced or substituted with symlink fails typed without widening", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve base", err)
		target := filepath.Join(base, "existing-dir")
		decoy := filepath.Join(base, "decoy-dir")
		testutil.FailErr(t, "mkdir target", os.Mkdir(target, 0o700))
		testutil.FailErr(t, "mkdir decoy", os.Mkdir(decoy, 0o700))

		targetID, err := fspath.EntryIdentity(target)
		testutil.FailErr(t, "identify target", err)

		makeExistingOpt := func(id string) hitl.ApprovalOption {
			return hitl.ApprovalOption{
				Authority: []hitl.ApprovalAuthorityDelta{{
					Kind: hitl.AuthorityGrant,
					Grant: &hitl.ApprovalGrant{
						ID:            "grant-existing",
						Scope:         hitl.ApprovalGrantScopeChat,
						ChatSessionID: "chat",
						Predicate: hitl.ApprovalGrantPredicate{
							Category: hitl.ApprovalGrantCategoryPath,
							Pattern:  target,
							Path:     &pathgrant.Path{Path: target, Access: pathgrant.AccessWrite, Tree: true},
						},
					},
					CheckedPathIdentities: map[string]string{target: id},
				}},
			}
		}

		// Replace target with a symlink to decoy.
		testutil.FailErr(t, "remove target", os.Remove(target))
		testutil.FailErr(t, "symlink target to decoy", os.Symlink(decoy, target))

		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		_, err = inst.InstallApprovalOption(t.Context(), "cp-symlink", makeExistingOpt(targetID))
		if err == nil {
			t.Fatal("expected symlink substitution refusal, got nil")
		}
		assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoverySymlinkSubstituted)
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
			t.Fatalf("symlink substitution persisted grant: %v", roots)
		}

		// Replace symlink with a newly recreated directory (different inode).
		testutil.FailErr(t, "remove symlink", os.Remove(target))
		testutil.FailErr(t, "recreate target", os.Mkdir(target, 0o700))
		_, err = inst.InstallApprovalOption(t.Context(), "cp-replaced", makeExistingOpt(targetID))
		if err == nil {
			t.Fatal("expected replaced-target refusal, got nil")
		}
		assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryTargetReplaced)
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
			t.Fatalf("replaced target persisted grant: %v", roots)
		}
	})
}

func TestPathAccessRecoveryPinnedAndUncheckedIdentities(t *testing.T) {
	actions := loadTestCheckpointActions(t)

	t.Run("failed identity lookup followed by accessible replacement cannot install unchecked grant", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve base", err)
		target := filepath.Join(base, "reappeared-dir")
		// Now-accessible replacement exists at submission time, but offer had no checked identity for it.
		testutil.FailErr(t, "mkdir replacement", os.Mkdir(target, 0o700))

		opt := hitl.ApprovalOption{
			Authority: []hitl.ApprovalAuthorityDelta{{
				Kind: hitl.AuthorityGrant,
				Grant: &hitl.ApprovalGrant{
					ID:            "grant-unchecked",
					Scope:         hitl.ApprovalGrantScopeChat,
					ChatSessionID: "chat",
					Predicate: hitl.ApprovalGrantPredicate{
						Category: hitl.ApprovalGrantCategoryPath,
						Pattern:  target,
						Path:     &pathgrant.Path{Path: target, Access: pathgrant.AccessWrite, Tree: true},
					},
				},
				RequireCheckedPathIdentity: true,
			}},
		}
		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		_, err = inst.InstallApprovalOption(t.Context(), "cp-unchecked", opt)
		if err == nil {
			t.Fatal("expected refusal when RequireCheckedPathIdentity is true and identity is absent")
		}
		assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryUnavailable)
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
			t.Fatalf("unchecked replacement installed grant: %v", roots)
		}
	})

	t.Run("existing directory carries DirectoryIdentity through ApplyGrant, rejects replacement, and rolls back", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve base", err)
		target := filepath.Join(base, "pinned-dir")
		testutil.FailErr(t, "mkdir target", os.Mkdir(target, 0o700))
		targetID, err := fspath.EntryIdentity(target)
		testutil.FailErr(t, "identify target", err)

		opt := hitl.ApprovalOption{
			Authority: []hitl.ApprovalAuthorityDelta{{
				Kind: hitl.AuthorityGrant,
				Grant: &hitl.ApprovalGrant{
					ID:            "grant-pinned",
					Scope:         hitl.ApprovalGrantScopeChat,
					ChatSessionID: "chat",
					Predicate: hitl.ApprovalGrantPredicate{
						Category: hitl.ApprovalGrantCategoryPath,
						Pattern:  target,
						Path:     &pathgrant.Path{Path: target, Access: pathgrant.AccessWrite, Tree: true},
					},
				},
				CheckedPathIdentities:      map[string]string{target: targetID},
				RequireCheckedPathIdentity: true,
			}},
		}
		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		undo, err := inst.InstallApprovalOption(t.Context(), "cp-pinned", opt)
		testutil.FailErr(t, "install pinned existing dir", err)

		grants := g.ListGrants("chat")
		if len(grants) != 1 || grants[0].DirectoryIdentity != targetID {
			t.Fatalf("installed grant DirectoryIdentity = %+v, want %q", grants, targetID)
		}
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 1 || roots[0] != target {
			t.Fatalf("session write roots = %v, want [%q]", roots, target)
		}

		// Rollback revokes the grant cleanly.
		undo()
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
			t.Fatalf("rollback left write roots behind: %v", roots)
		}

		// Re-install, then replace the directory with a new inode: subsequent access must NOT be authorized.
		undo2, err := inst.InstallApprovalOption(t.Context(), "cp-pinned-2", opt)
		testutil.FailErr(t, "reinstall pinned dir", err)
		defer undo2()

		testutil.FailErr(t, "remove original target", os.Remove(target))
		testutil.FailErr(t, "create replacement target", os.Mkdir(target, 0o700))
		if roots := writeRT.SessionWriteRoots("chat", ""); len(roots) != 0 {
			t.Fatalf("replacement directory remained authorized after inode change: %v", roots)
		}
		if live := g.ListGrants("chat"); len(live) != 0 {
			t.Fatalf("replacement directory grant was not evicted: %+v", live)
		}
	})
}

func TestPathAccessEndToEndCheckpointSubmissionToGrantStoreRecovery(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))
	tempParent := filepath.Join(base, "TemporaryItems")
	testutil.FailErr(t, "mkdir tempParent", os.Mkdir(tempParent, 0o700))
	leaf := filepath.Join(tempParent, "xcode-leaf")
	baseID, err := fspath.EntryIdentity(base)
	testutil.FailErr(t, "identify base", err)

	database := testdbfixture.Open(t, "e2e-path-recovery.db")
	testdbseed.InsertSessionWithRoot(t, database, "sess-e2e", testdbseed.DefaultProjectID, workspace)
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)

	g, _, writeRT := newPathGateFixture(t)
	inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
	checkpoints := hitl.NewCheckpoints(
		hitl.NewSQLStore(database),
		&events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
	)
	checkpoints.Authority.SetApprovalAuthorityInstaller(inst)
	actions := loadTestCheckpointActions(t)

	subj, err := pathgrant.BoundaryRefusalSubject(leaf, pathgrant.AccessWrite, true)
	testutil.FailErr(t, "BoundaryRefusalSubject", err)
	creations, err := hitl.ApprovedCreationsForSubject(subj)
	testutil.FailErr(t, "ApprovedCreationsForSubject", err)
	identities, err := hitl.CapturePathIdentities(subj)
	testutil.FailErr(t, "CapturePathIdentities", err)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "write_root", Args: map[string]any{"proposed_write_root": leaf}},
		Scope: hitl.ActionScope{
			ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
			SessionID: "sess-e2e", RootSessionID: "sess-e2e",
		},
	}
	plan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{subj},
		action,
		hitl.WithPathCreations(subj.Path, creations),
		hitl.WithPathIdentities(subj.Path, identities),
		hitl.WithPathAfterRefusal(true),
	)
	testutil.FailErr(t, "PathAccessPlan", err)

	pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:      "sess-e2e",
		Kind:           wire.CheckpointKindToolApproval,
		Title:          plan.Subject.Title,
		ToolCallID:     "call-e2e",
		ProjectID:      testdbseed.DefaultProjectID,
		Type:           hitl.DecisionTypeApprove,
		ProposedAction: &action,
		ApprovalPlan:   plan,
	})
	testutil.FailErr(t, "RequestCheckpoint", err)

	// Immediate parent vanishes before user submits the approval.
	testutil.FailErr(t, "remove tempParent", os.Remove(tempParent))

	// Rung 0 (leaf under vanished parent) -> typed 409 parent_missing, zero grants in store.
	_, err = checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-e2e", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}))
	if err == nil {
		t.Fatal("rung 0 unexpectedly succeeded after parent vanished")
	}
	assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryParentMissing)
	if len(g.ListGrants("sess-e2e")) != 0 {
		t.Fatalf("rung 0 failure persisted grants: %+v", g.ListGrants("sess-e2e"))
	}

	// Rung 1 (vanished immediate parent itself) -> typed 409 target_missing, zero grants in store.
	_, err = checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-e2e", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{1}))
	if err == nil {
		t.Fatal("rung 1 (vanished parent) unexpectedly succeeded")
	}
	assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryTargetMissing)
	if len(g.ListGrants("sess-e2e")) != 0 {
		t.Fatalf("rung 1 failure persisted grants: %+v", g.ListGrants("sess-e2e"))
	}

	// Rung 2 (known valid existing ancestor `base`) -> succeeds, persists grant with DirectoryIdentity=baseID.
	resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-e2e", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{2}))
	testutil.FailErr(t, "ResolveApprovalOptionBy rung 2", err)
	if resolved.Status != hitl.DecisionStatusApproved {
		t.Fatalf("resolved status = %q, want approved", resolved.Status)
	}
	grants := g.ListGrants("sess-e2e")
	if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != base || !grants[0].Predicate.Path.Tree || grants[0].DirectoryIdentity != baseID {
		t.Fatalf("persisted grant = %+v, want path=%q tree=true identity=%q", grants, base, baseID)
	}
	if roots := writeRT.SessionWriteRoots("sess-e2e", testdbseed.DefaultProjectID); len(roots) != 1 || roots[0] != base {
		t.Fatalf("session write roots = %v, want [%q]", roots, base)
	}
	if _, statErr := os.Lstat(tempParent); !os.IsNotExist(statErr) {
		t.Fatalf("vanished tempParent was recreated during ancestor grant: %v", statErr)
	}
}

func TestPathAccessPostOfferExistingTargetBecomesInaccessible(t *testing.T) {
	actions := loadTestCheckpointActions(t)

	for _, tc := range []struct {
		name      string
		lockChild bool
	}{
		{"ancestor becomes inaccessible after offer", false},
		{"existing leaf directory becomes inaccessible after offer", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve base", err)
			workspace := filepath.Join(base, "workspace")
			testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))
			ancestor := filepath.Join(base, "ancestor")
			existingLeaf := filepath.Join(ancestor, "existing-dir")
			testutil.FailErr(t, "mkdir existingLeaf", os.MkdirAll(existingLeaf, 0o700))

			database := testdbfixture.Open(t, "post-offer-inaccessible.db")
			testdbseed.InsertSessionWithRoot(t, database, "sess-inacc", testdbseed.DefaultProjectID, workspace)
			ctx := testdbseed.OwnerCaller(t, t.Context(), database)

			g, _, writeRT := newPathGateFixture(t)
			inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
			checkpoints := hitl.NewCheckpoints(
				hitl.NewSQLStore(database),
				&events.Publisher{Hub: events.NewMemoryHub()},
				authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
			)
			checkpoints.Authority.SetApprovalAuthorityInstaller(inst)

			// Existing directory (len(Create) == 0), initially accessible at offer time.
			subj, err := pathgrant.BoundaryRefusalSubject(existingLeaf, pathgrant.AccessWrite, true)
			testutil.FailErr(t, "BoundaryRefusalSubject", err)
			if len(subj.Create) != 0 {
				t.Fatalf("existing directory unexpectedly has Create=%v", subj.Create)
			}
			identities, err := hitl.CapturePathIdentities(subj)
			testutil.FailErr(t, "CapturePathIdentities", err)

			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "write_root", Args: map[string]any{"proposed_write_root": existingLeaf}},
				Scope: hitl.ActionScope{
					ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
					SessionID: "sess-inacc", RootSessionID: "sess-inacc",
				},
			}
			plan, err := hitl.PathAccessPlan(
				[]pathgrant.Subject{subj},
				action,
				hitl.WithPathIdentities(subj.Path, identities),
				hitl.WithPathAfterRefusal(true),
			)
			testutil.FailErr(t, "PathAccessPlan", err)

			pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID:      "sess-inacc",
				Kind:           wire.CheckpointKindToolApproval,
				Title:          plan.Subject.Title,
				ToolCallID:     "call-inacc",
				ProjectID:      testdbseed.DefaultProjectID,
				Type:           hitl.DecisionTypeApprove,
				ProposedAction: &action,
				ApprovalPlan:   plan,
			})
			testutil.FailErr(t, "RequestCheckpoint", err)

			// Target or its ancestor becomes inaccessible AFTER offer, BEFORE submission.
			lockPath := ancestor
			if tc.lockChild {
				lockPath = existingLeaf
			}
			testutil.FailErr(t, "chmod 0000 after offer", os.Chmod(lockPath, 0o000))
			t.Cleanup(func() { _ = os.Chmod(lockPath, 0o700) })

			_, err = checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-inacc", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}))
			if err == nil {
				t.Fatal("submission unexpectedly succeeded for post-offer inaccessible existing target")
			}
			var pathErr *hitl.PathAccessRecoveryError
			if !errors.As(err, &pathErr) || pathErr.Reason != hitl.PathRecoveryTargetInaccessible {
				t.Fatalf("err = %v, want PathAccessRecoveryError(%q)", err, hitl.PathRecoveryTargetInaccessible)
			}
			// Typed 409 approval_path_unavailable (target_inaccessible), never HTTP 500.
			assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryTargetInaccessible)
			if len(g.ListGrants("sess-inacc")) != 0 || len(writeRT.SessionWriteRoots("sess-inacc", testdbseed.DefaultProjectID)) != 0 {
				t.Fatalf("inaccessible target persisted grants: %+v", g.ListGrants("sess-inacc"))
			}

			if !tc.lockChild {
				// Stale/inaccessible ancestor must not block explicit selection of a still-bound accessible ancestor (rung 2 = base).
				baseID, idErr := fspath.EntryIdentity(base)
				testutil.FailErr(t, "base identity", idErr)
				resolved, ancestorErr := checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-inacc", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{2}))
				testutil.FailErr(t, "ResolveApprovalOptionBy accessible ancestor rung 2", ancestorErr)
				if resolved.Status != hitl.DecisionStatusApproved {
					t.Fatalf("resolved status = %q, want approved", resolved.Status)
				}
				grants := g.ListGrants("sess-inacc")
				if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != base || !grants[0].Predicate.Path.Tree || grants[0].DirectoryIdentity != baseID {
					t.Fatalf("persisted grant = %+v, want path=%q tree=true identity=%q", grants, base, baseID)
				}
			} else {
				// Stale/inaccessible target must not prevent rejecting/dismissing the pending checkpoint.
				rejected, rejectErr := checkpoints.ResolveCheckpoint(ctx, "sess-inacc", pending.CheckpointID, wire.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "ResolveCheckpoint reject", rejectErr)
				if rejected.Status != hitl.DecisionStatusRejected {
					t.Fatalf("rejected status = %q, want rejected", rejected.Status)
				}
				if len(g.ListGrants("sess-inacc")) != 0 || len(writeRT.SessionWriteRoots("sess-inacc", testdbseed.DefaultProjectID)) != 0 {
					t.Fatalf("rejected checkpoint persisted grants: %+v", g.ListGrants("sess-inacc"))
				}
			}
		})
	}
}

func TestPathAccessPostOfferCreateEntryAncestorBecomesInaccessible(t *testing.T) {
	actions := loadTestCheckpointActions(t)

	for _, tc := range []struct {
		name             string
		recoverByDismiss bool
	}{
		{"reject pending checkpoint when create ancestor becomes inaccessible", true},
		{"select still-bound accessible ancestor when create ancestor becomes inaccessible", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			testutil.FailErr(t, "resolve base", err)
			baseID, err := fspath.EntryIdentity(base)
			testutil.FailErr(t, "base identity", err)
			workspace := filepath.Join(base, "workspace")
			testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))
			ancestor := filepath.Join(base, "ancestor")
			parent := filepath.Join(ancestor, "parent")
			testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))
			missingLeaf := filepath.Join(parent, "new-dir")

			database := testdbfixture.Open(t, "post-offer-create-inaccessible.db")
			testdbseed.InsertSessionWithRoot(t, database, "sess-create-inacc", testdbseed.DefaultProjectID, workspace)
			ctx := testdbseed.OwnerCaller(t, t.Context(), database)

			g, _, writeRT := newPathGateFixture(t)
			inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
			checkpoints := hitl.NewCheckpoints(
				hitl.NewSQLStore(database),
				&events.Publisher{Hub: events.NewMemoryHub()},
				authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
			)
			checkpoints.Authority.SetApprovalAuthorityInstaller(inst)

			subj, err := pathgrant.BoundaryRefusalSubject(missingLeaf, pathgrant.AccessWrite, true)
			testutil.FailErr(t, "BoundaryRefusalSubject", err)
			if len(subj.Create) == 0 {
				t.Fatal("expected non-empty Create entries for missingLeaf")
			}
			creations, err := hitl.ApprovedCreationsForSubject(subj)
			testutil.FailErr(t, "ApprovedCreationsForSubject", err)
			identities, err := hitl.CapturePathIdentities(subj)
			testutil.FailErr(t, "CapturePathIdentities", err)

			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "write_root", Args: map[string]any{"proposed_write_root": missingLeaf}},
				Scope: hitl.ActionScope{
					ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
					SessionID: "sess-create-inacc", RootSessionID: "sess-create-inacc",
				},
			}
			plan, err := hitl.PathAccessPlan(
				[]pathgrant.Subject{subj},
				action,
				hitl.WithPathCreations(subj.Path, creations),
				hitl.WithPathIdentities(subj.Path, identities),
				hitl.WithPathAfterRefusal(true),
			)
			testutil.FailErr(t, "PathAccessPlan", err)

			pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
				SessionID:      "sess-create-inacc",
				Kind:           wire.CheckpointKindToolApproval,
				Title:          plan.Subject.Title,
				ToolCallID:     "call-create-inacc",
				ProjectID:      testdbseed.DefaultProjectID,
				Type:           hitl.DecisionTypeApprove,
				ProposedAction: &action,
				ApprovalPlan:   plan,
			})
			testutil.FailErr(t, "RequestCheckpoint", err)

			// Ancestor of the creation entry becomes inaccessible AFTER offer, BEFORE submission.
			testutil.FailErr(t, "chmod 0000 ancestor", os.Chmod(ancestor, 0o000))
			t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })

			// Rung 0 (missingLeaf under inaccessible ancestor) -> typed parent_inaccessible (HTTP 409).
			_, err = checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-create-inacc", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}))
			if err == nil {
				t.Fatal("rung 0 unexpectedly succeeded after create ancestor became inaccessible")
			}
			var pathErr *hitl.PathAccessRecoveryError
			if !errors.As(err, &pathErr) || pathErr.Reason != hitl.PathRecoveryParentInaccessible {
				t.Fatalf("err = %v, want PathAccessRecoveryError(%q)", err, hitl.PathRecoveryParentInaccessible)
			}
			assertTypedPathUnavailableHTTP(t, actions, err, hitl.PathRecoveryParentInaccessible)
			if len(g.ListGrants("sess-create-inacc")) != 0 || len(writeRT.SessionWriteRoots("sess-create-inacc", testdbseed.DefaultProjectID)) != 0 {
				t.Fatalf("failed create rung persisted grants: %+v", g.ListGrants("sess-create-inacc"))
			}

			if tc.recoverByDismiss {
				rejected, rejectErr := checkpoints.ResolveCheckpoint(ctx, "sess-create-inacc", pending.CheckpointID, wire.CheckpointKindToolApproval, &hitl.DecisionResult{Approved: false}, nil)
				testutil.FailErr(t, "ResolveCheckpoint reject", rejectErr)
				if rejected.Status != hitl.DecisionStatusRejected {
					t.Fatalf("rejected status = %q, want rejected", rejected.Status)
				}
				if len(g.ListGrants("sess-create-inacc")) != 0 {
					t.Fatalf("rejected checkpoint persisted grants: %+v", g.ListGrants("sess-create-inacc"))
				}
				return
			}

			// Rung 3 = base (0=missingLeaf, 1=parent, 2=ancestor, 3=base).
			resolved, ancestorErr := checkpoints.Authority.ResolveApprovalOptionBy(ctx, "sess-create-inacc", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{3}))
			testutil.FailErr(t, "ResolveApprovalOptionBy accessible ancestor rung 3", ancestorErr)
			if resolved.Status != hitl.DecisionStatusApproved {
				t.Fatalf("resolved status = %q, want approved", resolved.Status)
			}
			grants := g.ListGrants("sess-create-inacc")
			if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != base || !grants[0].Predicate.Path.Tree || grants[0].DirectoryIdentity != baseID {
				t.Fatalf("persisted grant = %+v, want path=%q tree=true identity=%q", grants, base, baseID)
			}
		})
	}
}

func TestPathAccessMixedValidAndMissingPostRefusalThroughRealInstall(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))
	writeDir := filepath.Join(base, "build-state")
	testutil.FailErr(t, "mkdir controlled write dir", os.MkdirAll(writeDir, 0o700))
	writeTarget := filepath.Join(writeDir, "report")
	missingRead := filepath.Join(base, "missing-protected-config")

	database := testdbfixture.Open(t, "mixed-post-refusal-install.db")
	testdbseed.InsertSessionWithRoot(t, database, "sess-mixed", testdbseed.DefaultProjectID, workspace)
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)

	g, _, writeRT := newPathGateFixture(t)
	readRT := approvalstate.NewSandboxPathGrantRuntime()
	readRT.SetPathGrantsSource(g.PathGrants, pathgrant.AccessRead)
	inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
	store := hitl.NewSQLStore(database)
	checkpoints := hitl.NewCheckpoints(
		store,
		&events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
	)
	checkpoints.Authority.SetApprovalAuthorityInstaller(inst)

	broker := &session.WriteRootCheckpointBroker{
		Checkpoints: checkpoints,
		Runtime:     writeRT,
		ReadRuntime: readRT,
		Authority:   g,
	}

	broker.ReviewPathRefusals(ctx, command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID:  "sess-mixed",
			ProjectID:  testdbseed.DefaultProjectID,
			ToolCallID: "call-mixed",
			ProjectDir: workspace,
			ToolName:   "command",
			Command:    "build",
		},
		ActionID:      "action-mixed",
		ReadDenyPaths: []string{missingRead},
		Observation: confine.Observation{
			Applied:           true,
			TerminationReason: "exited",
			FailedStages:      []string{"build"},
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: writeTarget, Count: 1},
					{Operation: "file-read-data", Layer: confine.FloorReadConfigured, Recovery: confine.RecoverReadPath, Target: missingRead, Count: 1},
				},
			},
		},
	})

	pending, err := store.ListPending(ctx)
	testutil.FailErr(t, "ListPending", err)
	if len(pending) != 1 {
		t.Fatalf("pending checkpoints = %d, want 1", len(pending))
	}
	if pending[0].SessionID != "sess-mixed" {
		t.Fatalf("pending SessionID = %q, want sess-mixed", pending[0].SessionID)
	}

	// Submit the surviving option through the real checkpoint submission + capabilityadmin installation boundary.
	resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
		ctx,
		"sess-mixed",
		pending[0].ID,
		"path_access_chat",
		hitl.HumanApproval().WithPathRungs([]int{0}),
	)
	testutil.FailErr(t, "ResolveApprovalOptionBy surviving write option", err)
	if resolved.Status != hitl.DecisionStatusApproved {
		t.Fatalf("resolved status = %q, want approved", resolved.Status)
	}

	// Authorized creation materialized writeTarget and installed exactly one usable write grant.
	if _, statErr := os.Lstat(writeTarget); statErr != nil {
		t.Fatalf("authorized write target %q was not realized on disk: %v", writeTarget, statErr)
	}
	grants := g.ListGrants("sess-mixed")
	if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != writeTarget || grants[0].Predicate.Path.Access != pathgrant.AccessWrite {
		t.Fatalf("persisted grants = %+v, want exactly 1 write grant for %q", grants, writeTarget)
	}
	pathGrants := g.PathGrants("sess-mixed", testdbseed.DefaultProjectID)
	if len(pathGrants) != 1 || !pathgrant.Covers(pathGrants[0], writeTarget, pathgrant.AccessWrite) {
		t.Fatalf("gate path grants = %+v, want 1 grant covering write to %q", pathGrants, writeTarget)
	}

	// Even if the excluded missing read target appears later, it acquires zero grants.
	testutil.FailErr(t, "create late missingRead", os.WriteFile(missingRead, []byte("late"), 0o600))
	if readRoots := readRT.SessionWriteRoots("sess-mixed", testdbseed.DefaultProjectID); len(readRoots) != 0 {
		t.Fatalf("late-appearing missing read target acquired read grants: %v", readRoots)
	}
	for _, pg := range g.PathGrants("sess-mixed", testdbseed.DefaultProjectID) {
		if pg.Access == pathgrant.AccessRead || pathgrant.Covers(pg, missingRead, pathgrant.AccessRead) {
			t.Fatalf("late-appearing missing read target acquired gate grant: %+v", pg)
		}
	}
}

func TestPathAccessUnopenableStatableParentExcludedBeforeDisplay(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))

	// Execute-only directory (0111): Lstat and EntryIdentity succeed, and missing
	// children stat as ENOENT, but open(O_RDONLY|O_DIRECTORY) fails with EACCES.
	unopenableParent := filepath.Join(base, "unopenable-parent")
	testutil.FailErr(t, "mkdir unopenableParent", os.Mkdir(unopenableParent, 0o700))
	testutil.FailErr(t, "chmod 0111 unopenableParent", os.Chmod(unopenableParent, 0o111))
	t.Cleanup(func() { _ = os.Chmod(unopenableParent, 0o700) })

	if _, err := os.Lstat(unopenableParent); err != nil {
		t.Fatalf("fixture precondition Lstat failed: %v", err)
	}
	if _, err := fspath.EntryIdentity(unopenableParent); err != nil {
		t.Fatalf("fixture precondition EntryIdentity failed: %v", err)
	}

	unopenableLeaf := filepath.Join(unopenableParent, "leaf")
	validParent := filepath.Join(base, "valid-parent")
	testutil.FailErr(t, "mkdir validParent", os.Mkdir(validParent, 0o700))
	validLeaf := filepath.Join(validParent, "report")

	t.Run("unusable target alone emits no checkpoint or grant recommendation", func(t *testing.T) {
		database := testdbfixture.Open(t, "unopenable-only.db")
		testdbseed.InsertSessionWithRoot(t, database, "sess-unopen-only", testdbseed.DefaultProjectID, workspace)
		ctx := testdbseed.OwnerCaller(t, t.Context(), database)

		g, _, writeRT := newPathGateFixture(t)
		store := hitl.NewSQLStore(database)
		checkpoints := hitl.NewCheckpoints(
			store,
			&events.Publisher{Hub: events.NewMemoryHub()},
			authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
		)
		broker := &session.WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: writeRT, Authority: g}
		broker.ReviewPathRefusals(ctx, command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-unopen-only", ProjectID: testdbseed.DefaultProjectID,
				ToolCallID: "call-unopen-only", ProjectDir: workspace, ToolName: "command", Command: "build",
			},
			ActionID: "action-unopen-only",
			Observation: confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"build"},
				Refusals: confine.SandboxRefusals{
					Witness: confine.WitnessKernel,
					Refusals: []confine.SandboxRefusal{
						{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: unopenableLeaf, Count: 1},
					},
				},
			},
		})

		pending, err := store.ListPending(ctx)
		testutil.FailErr(t, "ListPending", err)
		if len(pending) != 0 {
			t.Fatalf("unopenable statable target raised %d pending checkpoints, want 0", len(pending))
		}
	})

	t.Run("mixed unusable target and valid neighbor offers only valid neighbor", func(t *testing.T) {
		database := testdbfixture.Open(t, "unopenable-mixed.db")
		testdbseed.InsertSessionWithRoot(t, database, "sess-unopen-mixed", testdbseed.DefaultProjectID, workspace)
		ctx := testdbseed.OwnerCaller(t, t.Context(), database)

		g, _, writeRT := newPathGateFixture(t)
		inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
		store := hitl.NewSQLStore(database)
		checkpoints := hitl.NewCheckpoints(
			store,
			&events.Publisher{Hub: events.NewMemoryHub()},
			authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
		)
		checkpoints.Authority.SetApprovalAuthorityInstaller(inst)
		broker := &session.WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: writeRT, Authority: g}
		broker.ReviewPathRefusals(ctx, command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-unopen-mixed", ProjectID: testdbseed.DefaultProjectID,
				ToolCallID: "call-unopen-mixed", ProjectDir: workspace, ToolName: "command", Command: "build",
			},
			ActionID: "action-unopen-mixed",
			Observation: confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"build"},
				Refusals: confine.SandboxRefusals{
					Witness: confine.WitnessKernel,
					Refusals: []confine.SandboxRefusal{
						{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: unopenableLeaf, Count: 1},
						{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: validLeaf, Count: 1},
					},
				},
			},
		})

		pending, err := store.ListPending(ctx)
		testutil.FailErr(t, "ListPending", err)
		if len(pending) != 1 {
			t.Fatalf("pending checkpoints = %d, want 1", len(pending))
		}
		// Serialized approval_plan carries only the valid neighbor, never the unopenable target.
		planMap, _ := pending[0].Payload["approval_plan"].(map[string]any)
		subjects, _ := planMap["path_subjects"].([]any)
		if len(subjects) != 1 {
			t.Fatalf("serialized path_subjects = %+v, want 1 valid subject", subjects)
		}
		subjMap, _ := subjects[0].(map[string]any)
		if subjMap["path"] != validLeaf {
			t.Fatalf("serialized subject path = %v, want %q", subjMap["path"], validLeaf)
		}
		if planMap["recommended_option_id"] != "path_access_chat" {
			t.Fatalf("recommended_option_id = %v, want path_access_chat", planMap["recommended_option_id"])
		}

		resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-unopen-mixed", pending[0].ID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy valid neighbor", err)
		if resolved.Status != hitl.DecisionStatusApproved {
			t.Fatalf("resolved status = %q, want approved", resolved.Status)
		}
		pathGrants := g.PathGrants("sess-unopen-mixed", testdbseed.DefaultProjectID)
		if len(pathGrants) != 1 || !pathgrant.Covers(pathGrants[0], validLeaf, pathgrant.AccessWrite) || pathgrant.Covers(pathGrants[0], unopenableLeaf, pathgrant.AccessWrite) {
			t.Fatalf("installed path grants = %+v, want only %q", pathGrants, validLeaf)
		}
	})
}

func TestPathAccessReadOnlyExistingDirAllowedVsCreationParentExcluded(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))

	readOnlyDir := filepath.Join(base, "readonly-dir")
	testutil.FailErr(t, "mkdir readOnlyDir", os.Mkdir(readOnlyDir, 0o700))
	testutil.FailErr(t, "chmod 0400 readOnlyDir", os.Chmod(readOnlyDir, 0o400))
	t.Cleanup(func() { _ = os.Chmod(readOnlyDir, 0o700) })

	// 1. Existing 0400 directory (readable for listing, no +x search) succeeds
	// up-front capture and real installation via held-fd FileIdentity.
	readSubj, err := pathgrant.BoundaryRefusalSubject(readOnlyDir, pathgrant.AccessRead, true)
	testutil.FailErr(t, "BoundaryRefusalSubject readOnlyDir", err)
	identities, err := hitl.CapturePathIdentities(readSubj)
	testutil.FailErr(t, "CapturePathIdentities on 0400 existing dir", err)
	if identities[readOnlyDir] == "" {
		t.Fatalf("0400 existing dir missing bound identity: %+v", identities)
	}

	database := testdbfixture.Open(t, "readonly-dir-check.db")
	testdbseed.InsertSessionWithRoot(t, database, "sess-ro", testdbseed.DefaultProjectID, workspace)
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)

	g, _, _ := newPathGateFixture(t)
	inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
	store := hitl.NewSQLStore(database)
	checkpoints := hitl.NewCheckpoints(
		store,
		&events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
	)
	checkpoints.Authority.SetApprovalAuthorityInstaller(inst)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read_path", Args: map[string]any{"path": readOnlyDir}},
		Scope: hitl.ActionScope{
			ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
			SessionID: "sess-ro", RootSessionID: "sess-ro",
		},
	}
	plan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{readSubj},
		action,
		hitl.WithPathIdentities(readSubj.Path, identities),
		hitl.WithPathAfterRefusal(true),
	)
	testutil.FailErr(t, "PathAccessPlan on 0400 existing dir", err)
	pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID: "sess-ro", Kind: wire.CheckpointKindToolApproval,
		Title: plan.Subject.Title, ToolCallID: "call-ro", ProjectID: testdbseed.DefaultProjectID,
		Type: hitl.DecisionTypeApprove, ProposedAction: &action, ApprovalPlan: plan,
	})
	testutil.FailErr(t, "RequestCheckpoint on 0400 existing dir", err)
	resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
		ctx, "sess-ro", pending.CheckpointID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}),
	)
	testutil.FailErr(t, "ResolveApprovalOptionBy on 0400 existing dir", err)
	if resolved.Status != hitl.DecisionStatusApproved {
		t.Fatalf("resolved status = %q, want approved", resolved.Status)
	}
	grants := g.ListGrants("sess-ro")
	if len(grants) != 1 || grants[0].DirectoryIdentity != identities[readOnlyDir] {
		t.Fatalf("0400 existing dir grants = %+v, want DirectoryIdentity=%q", grants, identities[readOnlyDir])
	}

	// 2. Child creation under a 0400 parent (lacks +x search needed by Mkdirat/Openat)
	// fails up-front via InspectApprovedCreationParent.
	if _, err := fseffect.InspectApprovedCreationParent(readOnlyDir); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("InspectApprovedCreationParent(0400) err = %v, want permission error", err)
	}
	child := filepath.Join(readOnlyDir, "new-child")
	childSubj := pathgrant.Subject{
		Path:   child,
		Access: pathgrant.AccessWrite,
		Folder: true,
		Create: []string{child},
		Rungs:  []string{child, readOnlyDir, base},
	}
	var pathErr *hitl.PathAccessRecoveryError
	if _, err := hitl.CapturePathIdentities(childSubj); !errors.As(err, &pathErr) || pathErr.Reason != hitl.PathRecoveryParentInaccessible {
		t.Fatalf("CapturePathIdentities(child under 0400) err = %v, want PathRecoveryParentInaccessible", err)
	}
}

func TestPathAccessNonWritable0555CreationParentExcludedBeforeDisplay(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))

	// 0555 parent: readable + searchable (open O_RDONLY|O_DIRECTORY and stat(".")
	// both succeed), but NOT writable so child creation would fail EACCES.
	nonWritableParent := filepath.Join(base, "readonly-0555-parent")
	testutil.FailErr(t, "mkdir 0555 parent", os.Mkdir(nonWritableParent, 0o700))
	testutil.FailErr(t, "chmod 0555 parent", os.Chmod(nonWritableParent, 0o555))
	t.Cleanup(func() { _ = os.Chmod(nonWritableParent, 0o700) })

	// Existing 0555 directory read-only listing MUST still succeed.
	if id, err := fseffect.InspectApprovedDirectory(nonWritableParent); err != nil || id == "" {
		t.Fatalf("InspectApprovedDirectory(0555) = (%q, %v), want non-empty identity", id, err)
	}
	// Creation parent check MUST reject 0555 via effective W_OK|X_OK.
	if _, err := fseffect.InspectApprovedCreationParent(nonWritableParent); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("InspectApprovedCreationParent(0555) err = %v, want permission error", err)
	}

	nonWritableLeaf := filepath.Join(nonWritableParent, "new-child")
	validParent := filepath.Join(base, "valid-writable-parent")
	testutil.FailErr(t, "mkdir validParent", os.Mkdir(validParent, 0o700))
	validLeaf := filepath.Join(validParent, "report")

	database := testdbfixture.Open(t, "nonwritable-0555-parent.db")
	testdbseed.InsertSessionWithRoot(t, database, "sess-0555", testdbseed.DefaultProjectID, workspace)
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)

	g, _, writeRT := newPathGateFixture(t)
	inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
	store := hitl.NewSQLStore(database)
	checkpoints := hitl.NewCheckpoints(
		store,
		&events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
	)
	checkpoints.Authority.SetApprovalAuthorityInstaller(inst)
	broker := &session.WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: writeRT, Authority: g}

	broker.ReviewPathRefusals(ctx, command.PathRefusalReview{
		SandboxWriteRootAsk: command.SandboxWriteRootAsk{
			SessionID: "sess-0555", ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "call-0555", ProjectDir: workspace, ToolName: "command", Command: "build",
		},
		ActionID: "action-0555",
		Observation: confine.Observation{
			Applied: true, TerminationReason: "exited", FailedStages: []string{"build"},
			Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel,
				Refusals: []confine.SandboxRefusal{
					{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: nonWritableLeaf, Count: 1},
					{Operation: "file-write-create", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: validLeaf, Count: 1},
				},
			},
		},
	})

	pending, err := store.ListPending(ctx)
	testutil.FailErr(t, "ListPending", err)
	if len(pending) != 1 {
		t.Fatalf("pending checkpoints = %d, want 1", len(pending))
	}
	planMap, _ := pending[0].Payload["approval_plan"].(map[string]any)
	subjects, _ := planMap["path_subjects"].([]any)
	if len(subjects) != 1 || subjects[0].(map[string]any)["path"] != validLeaf {
		t.Fatalf("serialized path_subjects = %+v, want only %q", subjects, validLeaf)
	}

	resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
		ctx, "sess-0555", pending[0].ID, "path_access_chat", hitl.HumanApproval().WithPathRungs([]int{0}),
	)
	testutil.FailErr(t, "ResolveApprovalOptionBy valid neighbor", err)
	if resolved.Status != hitl.DecisionStatusApproved {
		t.Fatalf("resolved status = %q, want approved", resolved.Status)
	}
	pathGrants := g.PathGrants("sess-0555", testdbseed.DefaultProjectID)
	if len(pathGrants) != 1 || !pathgrant.Covers(pathGrants[0], validLeaf, pathgrant.AccessWrite) || pathgrant.Covers(pathGrants[0], nonWritableLeaf, pathgrant.AccessWrite) {
		t.Fatalf("installed path grants = %+v, want only %q", pathGrants, validLeaf)
	}
}

func newE2RecoveryHarness(t *testing.T, dbName, sessionID, workspace string) (context.Context, *hitl.Checkpoints, *hitl.SQLStore, *settings.RuleApprovalGate, *approvalstate.SandboxPathGrantRuntime, *session.WriteRootCheckpointBroker) {
	t.Helper()
	database := testdbfixture.Open(t, dbName)
	testdbseed.InsertSessionWithRoot(t, database, sessionID, testdbseed.DefaultProjectID, workspace)
	ctx := testdbseed.OwnerCaller(t, t.Context(), database)
	g, _, writeRT := newPathGateFixture(t)
	inst := &Installation{Gate: g, authorityMu: &sync.Mutex{}}
	store := hitl.NewSQLStore(database)
	checkpoints := hitl.NewCheckpoints(
		store,
		&events.Publisher{Hub: events.NewMemoryHub()},
		authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
	)
	checkpoints.Authority.SetApprovalAuthorityInstaller(inst)
	broker := &session.WriteRootCheckpointBroker{Checkpoints: checkpoints, Runtime: writeRT, Authority: g}
	return ctx, checkpoints, store, g, writeRT, broker
}

func TestPathAccessE2MissingChildRungZeroOfferToInstallNoWidening(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))

	t.Run("compiledPathAccessPlan mkdir missing directory realizes rung 0 without widening", func(t *testing.T) {
		sibling := filepath.Join(base, "valid-sibling-compiled-dir")
		testutil.FailErr(t, "mkdir sibling", os.Mkdir(sibling, 0o700))
		child := filepath.Join(sibling, "child")

		ctx, checkpoints, _, g, writeRT, _ := newE2RecoveryHarness(t, "e2-compiled-mkdir.db", "sess-e2-dir", workspace)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "mkdir", Files: []string{child}},
			Scope: hitl.ActionScope{
				ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
				SessionID: "sess-e2-dir", RootSessionID: "sess-e2-dir",
			},
		}
		pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID: "sess-e2-dir", Kind: wire.CheckpointKindToolApproval,
			Title: "Create directory", ToolCallID: "call-e2-dir",
			ProjectID: testdbseed.DefaultProjectID, Type: hitl.DecisionTypeApprove,
			Decision: &gate.Decision{Primary: wire.GateOutsideRootsWrite}, ProposedAction: &action,
		})
		testutil.FailErr(t, "RequestCheckpoint compiledPathAccessPlan mkdir", err)

		resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-e2-dir", pending.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{0}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 0", err)
		if resolved.Status != hitl.DecisionStatusApproved {
			t.Fatalf("resolved status = %q, want approved", resolved.Status)
		}
		info, statErr := os.Lstat(child)
		testutil.FailErr(t, "lstat realized child dir", statErr)
		if !info.IsDir() {
			t.Fatalf("realized %q is not a directory", child)
		}
		childID, idErr := fspath.EntryIdentity(child)
		testutil.FailErr(t, "child identity", idErr)
		grants := g.ListGrants("sess-e2-dir")
		if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != child || !grants[0].Predicate.Path.Tree || grants[0].DirectoryIdentity != childID {
			t.Fatalf("persisted grants = %+v, want exact dir grant for %q (no widening to %q)", grants, child, sibling)
		}
		if roots := writeRT.SessionWriteRoots("sess-e2-dir", testdbseed.DefaultProjectID); len(roots) != 1 || roots[0] != child {
			t.Fatalf("session write roots = %v, want [%q]", roots, child)
		}
	})

	t.Run("compiledPathAccessPlan write missing exact file realizes rung 0 without widening", func(t *testing.T) {
		sibling := filepath.Join(base, "valid-sibling-compiled-file")
		testutil.FailErr(t, "mkdir sibling", os.Mkdir(sibling, 0o700))
		targetFile := filepath.Join(sibling, "notes.txt")

		ctx, checkpoints, _, g, _, _ := newE2RecoveryHarness(t, "e2-compiled-file.db", "sess-e2-file", workspace)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{targetFile}},
			Scope: hitl.ActionScope{
				ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
				SessionID: "sess-e2-file", RootSessionID: "sess-e2-file",
			},
		}
		pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID: "sess-e2-file", Kind: wire.CheckpointKindToolApproval,
			Title: "Write file", ToolCallID: "call-e2-file",
			ProjectID: testdbseed.DefaultProjectID, Type: hitl.DecisionTypeApprove,
			Decision: &gate.Decision{Primary: wire.GateOutsideRootsWrite}, ProposedAction: &action,
		})
		testutil.FailErr(t, "RequestCheckpoint compiledPathAccessPlan write", err)

		resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-e2-file", pending.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{0}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 0", err)
		if resolved.Status != hitl.DecisionStatusApproved {
			t.Fatalf("resolved status = %q, want approved", resolved.Status)
		}
		info, statErr := os.Lstat(targetFile)
		testutil.FailErr(t, "lstat realized file", statErr)
		if !info.Mode().IsRegular() {
			t.Fatalf("realized %q mode = %v, want regular file", targetFile, info.Mode())
		}
		grants := g.ListGrants("sess-e2-file")
		if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != targetFile || grants[0].Predicate.Path.Tree {
			t.Fatalf("persisted grants = %+v, want exact file grant for %q (no widening to %q)", grants, targetFile, sibling)
		}
	})

	t.Run("post-refusal mkdir -p missing child through ReviewPathRefusals realizes rung 0", func(t *testing.T) {
		sibling := filepath.Join(base, "valid-sibling-refusal")
		testutil.FailErr(t, "mkdir sibling", os.Mkdir(sibling, 0o700))
		child := filepath.Join(sibling, "child")

		ctx, checkpoints, store, g, writeRT, broker := newE2RecoveryHarness(t, "e2-refusal-mkdir.db", "sess-e2-refusal", workspace)

		broker.ReviewPathRefusals(ctx, command.PathRefusalReview{
			SandboxWriteRootAsk: command.SandboxWriteRootAsk{
				SessionID: "sess-e2-refusal", ProjectID: testdbseed.DefaultProjectID,
				ToolCallID: "call-e2-refusal", ProjectDir: workspace, ToolName: "command", Command: "mkdir -p " + child,
			},
			ActionID: "action-e2-refusal",
			Observation: confine.Observation{
				Applied: true, TerminationReason: "exited", FailedStages: []string{"mkdir"},
				Refusals: confine.SandboxRefusals{
					Witness: confine.WitnessKernel,
					Refusals: []confine.SandboxRefusal{
						{Operation: "file-write-create", CreatesDirectory: true, Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot, Target: child, Count: 1},
					},
				},
			},
		})

		pending, err := store.ListPending(ctx)
		testutil.FailErr(t, "ListPending", err)
		if len(pending) != 1 {
			t.Fatalf("pending checkpoints = %d, want 1", len(pending))
		}
		resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-e2-refusal", pending[0].ID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{0}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 0", err)
		if resolved.Status != hitl.DecisionStatusApproved {
			t.Fatalf("resolved status = %q, want approved", resolved.Status)
		}
		info, statErr := os.Lstat(child)
		testutil.FailErr(t, "lstat realized child dir", statErr)
		if !info.IsDir() {
			t.Fatalf("realized %q is not a directory", child)
		}
		grants := g.ListGrants("sess-e2-refusal")
		if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != child || !grants[0].Predicate.Path.Tree {
			t.Fatalf("persisted grants = %+v, want exact dir grant for %q (no widening to %q)", grants, child, sibling)
		}
		if roots := writeRT.SessionWriteRoots("sess-e2-refusal", testdbseed.DefaultProjectID); len(roots) != 1 || roots[0] != child {
			t.Fatalf("session write roots = %v, want [%q]", roots, child)
		}
	})
}

func TestPathAccessPreSpawnExistingAncestorSelectionAndReplacement(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	workspace := filepath.Join(base, "workspace")
	testutil.FailErr(t, "mkdir workspace", os.Mkdir(workspace, 0o700))

	t.Run("valid existing ancestor before spawn pins DirectoryIdentity without creating descendant", func(t *testing.T) {
		sibling := filepath.Join(base, "pre-spawn-valid-ancestor")
		testutil.FailErr(t, "mkdir sibling", os.Mkdir(sibling, 0o700))
		siblingID, err := fspath.EntryIdentity(sibling)
		testutil.FailErr(t, "sibling identity", err)
		child := filepath.Join(sibling, "child")

		ctx, checkpoints, _, g, _, _ := newE2RecoveryHarness(t, "pre-spawn-valid.db", "sess-pre-valid", workspace)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "mkdir", Files: []string{child}},
			Scope: hitl.ActionScope{
				ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
				SessionID: "sess-pre-valid", RootSessionID: "sess-pre-valid",
			},
		}
		pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID: "sess-pre-valid", Kind: wire.CheckpointKindToolApproval,
			Title: "Create directory", ToolCallID: "call-pre-valid",
			ProjectID: testdbseed.DefaultProjectID, Type: hitl.DecisionTypeApprove,
			Decision: &gate.Decision{Primary: wire.GateOutsideRootsWrite}, ProposedAction: &action,
		})
		testutil.FailErr(t, "RequestCheckpoint", err)

		resolved, err := checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-pre-valid", pending.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{1}),
		)
		testutil.FailErr(t, "ResolveApprovalOptionBy rung 1", err)
		if resolved.Status != hitl.DecisionStatusApproved {
			t.Fatalf("resolved status = %q, want approved", resolved.Status)
		}
		if _, statErr := os.Lstat(child); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("selecting existing ancestor unexpectedly created descendant %q (err=%v)", child, statErr)
		}
		grants := g.ListGrants("sess-pre-valid")
		if len(grants) != 1 || grants[0].Predicate.Path == nil || grants[0].Predicate.Path.Path != sibling || !grants[0].Predicate.Path.Tree || grants[0].DirectoryIdentity != siblingID {
			t.Fatalf("persisted grants = %+v, want pinned tree grant for %q (id=%q)", grants, sibling, siblingID)
		}
	})

	t.Run("replaced existing ancestor before spawn fails closed with zero effects or grants", func(t *testing.T) {
		sibling := filepath.Join(base, "pre-spawn-replaced-ancestor")
		testutil.FailErr(t, "mkdir sibling", os.Mkdir(sibling, 0o700))
		child := filepath.Join(sibling, "child")

		ctx, checkpoints, _, g, _, _ := newE2RecoveryHarness(t, "pre-spawn-replaced.db", "sess-pre-replaced", workspace)
		action := hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "mkdir", Files: []string{child}},
			Scope: hitl.ActionScope{
				ProjectID: testdbseed.DefaultProjectID, ProjectDir: workspace,
				SessionID: "sess-pre-replaced", RootSessionID: "sess-pre-replaced",
			},
		}
		pending, err := checkpoints.RequestCheckpoint(ctx, hitl.CheckpointRequest{
			SessionID: "sess-pre-replaced", Kind: wire.CheckpointKindToolApproval,
			Title: "Create directory", ToolCallID: "call-pre-replaced",
			ProjectID: testdbseed.DefaultProjectID, Type: hitl.DecisionTypeApprove,
			Decision: &gate.Decision{Primary: wire.GateOutsideRootsWrite}, ProposedAction: &action,
		})
		testutil.FailErr(t, "RequestCheckpoint", err)

		// Replace sibling directory with a different directory (new inode) before approval.
		replacement := filepath.Join(base, "pre-spawn-replacement-dir")
		testutil.FailErr(t, "mkdir replacement", os.Mkdir(replacement, 0o700))
		testutil.FailErr(t, "remove original sibling", os.Remove(sibling))
		testutil.FailErr(t, "rename replacement into sibling", os.Rename(replacement, sibling))

		_, err = checkpoints.Authority.ResolveApprovalOptionBy(
			ctx, "sess-pre-replaced", pending.CheckpointID, "path_access_chat",
			hitl.HumanApproval().WithPathRungs([]int{1}),
		)
		var pathErr *hitl.PathAccessRecoveryError
		if !errors.As(err, &pathErr) || pathErr.Reason != hitl.PathRecoveryTargetReplaced {
			t.Fatalf("ResolveApprovalOptionBy err = %v, want PathAccessRecoveryError(%s)", err, hitl.PathRecoveryTargetReplaced)
		}
		if _, statErr := os.Lstat(child); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("replaced ancestor created descendant %q (err=%v)", child, statErr)
		}
		if grants := g.ListGrants("sess-pre-replaced"); len(grants) != 0 {
			t.Fatalf("replaced ancestor installed grants = %+v, want 0", grants)
		}
	})
}
