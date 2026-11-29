//go:build darwin || linux

package capabilityadmin

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApprovedWriteRootDirectoryCreatesBeforeInstallingGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	path := filepath.Join(parent, "new")
	s := &Installation{WriteRoots: approvalstate.NewSandboxPathGrantRuntime(), authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, path)
	undo, err := s.InstallApprovalOption(t.Context(), "cp", option)
	testutil.FailErr(t, "install approved directory", err)
	info, err := os.Lstat(path)
	testutil.FailErr(t, "observe directory", err)
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("approved directory mode = %v", info.Mode())
	}
	if got := s.WriteRoots.SessionWriteRoots("chat"); len(got) != 1 || got[0] != path {
		t.Fatalf("installed roots = %v", got)
	}
	duplicate, err := s.InstallApprovalOption(t.Context(), "cp", option)
	if err != nil || duplicate == nil {
		t.Fatalf("repeat approval rollback=%t error=%v", duplicate != nil, err)
	}
	duplicate()
	if got := s.WriteRoots.SessionWriteRoots("chat"); len(got) != 1 {
		t.Fatalf("repeat approval removed the original authority: %v", got)
	}
	undo()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("uncommitted directory remains: %v", err)
	}
	if got := s.WriteRoots.SessionWriteRoots("chat"); len(got) != 0 {
		t.Fatalf("rolled-back roots = %v", got)
	}
}

func TestApprovedWriteRootDirectoryFailureLeavesNoGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	first, occupied := filepath.Join(parent, "new"), filepath.Join(parent, "occupied")
	s := &Installation{WriteRoots: approvalstate.NewSandboxPathGrantRuntime(), authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, first, occupied)
	testutil.FailErr(t, "occupy second approved directory", os.Mkdir(occupied, 0o700))
	if _, err := s.InstallApprovalOption(t.Context(), "cp", option); err == nil {
		t.Fatal("occupied directory unexpectedly installed authority")
	}
	if got := s.WriteRoots.SessionWriteRoots("chat"); len(got) != 0 {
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
	delta := hitl.ApprovalAuthorityDelta{
		Kind: hitl.AuthorityWriteRootChat, Grant: &hitl.ApprovalGrant{ID: "grant-dir"},
		ChatSessionID: "chat", WriteRoots: roots,
	}
	for _, path := range roots {
		delta.CreateDirectories = append(delta.CreateDirectories, hitl.ApprovedWriteRootCreation{Path: path, ParentIdentity: parentID})
	}
	return hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{delta}}
}
