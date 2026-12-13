//go:build darwin || linux

package capabilityadmin

import (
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
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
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
