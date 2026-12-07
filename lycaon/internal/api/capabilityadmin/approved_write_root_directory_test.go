//go:build darwin || linux

package capabilityadmin

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApprovedWriteRootDirectoryCreatesBeforeInstallingGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	path := filepath.Join(parent, "new")
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(gate.PathGrants, pathgrant.AccessWrite)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, path)
	undo, err := s.InstallApprovalOption(t.Context(), "cp", option)
	testutil.FailErr(t, "install approved directory", err)
	info, err := os.Lstat(path)
	testutil.FailErr(t, "observe directory", err)
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("approved directory mode = %v", info.Mode())
	}
	if got := writeRT.SessionWriteRoots("chat"); len(got) != 1 || got[0] != path {
		t.Fatalf("installed roots = %v", got)
	}
	duplicate, err := s.InstallApprovalOption(t.Context(), "cp", option)
	if err != nil || duplicate == nil {
		t.Fatalf("repeat approval rollback=%t error=%v", duplicate != nil, err)
	}
	duplicate()
	if got := writeRT.SessionWriteRoots("chat"); len(got) != 1 {
		t.Fatalf("repeat approval removed the original authority: %v", got)
	}
	undo()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("uncommitted directory remains: %v", err)
	}
	if got := writeRT.SessionWriteRoots("chat"); len(got) != 0 {
		t.Fatalf("rolled-back roots = %v", got)
	}
}

func TestApprovedWriteRootDirectoryFailureLeavesNoGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	first, occupied := filepath.Join(parent, "new"), filepath.Join(parent, "occupied")
	gate := settings.NewRuleApprovalGate(nil, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	writeRT := approvalstate.NewSandboxPathGrantRuntime()
	writeRT.SetPathGrantsSource(gate.PathGrants, pathgrant.AccessWrite)
	s := &Installation{Gate: gate, authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, first, occupied)
	testutil.FailErr(t, "occupy second approved directory", os.Mkdir(occupied, 0o700))
	if _, err := s.InstallApprovalOption(t.Context(), "cp", option); err == nil {
		t.Fatal("occupied directory unexpectedly installed authority")
	}
	if got := writeRT.SessionWriteRoots("chat"); len(got) != 0 {
		t.Fatalf("failed directory transaction installed roots: %v", got)
	}
	if _, err := os.Lstat(first); !os.IsNotExist(err) {
		t.Fatalf("new directory remains after failed transaction: %v", err)
	}
	if info, err := os.Lstat(occupied); err != nil || !info.IsDir() {
		t.Fatalf("occupied directory was modified: %v %v", info, err)
	}
}

func approvedDirectoryOption(t *testing.T, parent string, roots ...string) hitl.ApprovalOption {
	t.Helper()
	parentID, err := fspath.EntryIdentity(parent)
	testutil.FailErr(t, "identify parent", err)
	deltas := make([]hitl.ApprovalAuthorityDelta, 0, len(roots))
	for i, path := range roots {
		canonical := pathgrant.Canonical(path)
		id := "grant-dir"
		if i > 0 {
			id = "grant-dir-2"
		}
		deltas = append(deltas, hitl.ApprovalAuthorityDelta{
			Kind: hitl.AuthorityGenericGrant,
			Grant: &hitl.ApprovalGrant{
				ID: id, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
				Predicate: hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath, Pattern: canonical,
					Path: &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: true},
				},
			},
			CreateDirectories: []hitl.ApprovedWriteRootCreation{{Path: canonical, ParentIdentity: parentID}},
		})
	}
	return hitl.ApprovalOption{Authority: deltas}
}
