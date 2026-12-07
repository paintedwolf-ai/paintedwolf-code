//go:build darwin || linux

package capabilityadmin

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestApprovedWriteRootDirectoryCreatesBeforeInstallingGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	path := filepath.Join(parent, "new")
	gate, _, writeRT := newPathGateFixture(t)
	s := &Installation{Gate: gate, WriteRoots: writeRT, authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, path)
	undo, err := s.InstallApprovalOption(t.Context(), "cp", option)
	testutil.FailErr(t, "install approved directory", err)
	info, err := os.Lstat(path)
	testutil.FailErr(t, "observe directory", err)
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("approved directory mode = %v", info.Mode())
	}
	if got := s.WriteRoots.SessionWriteRoots("chat", ""); len(got) != 1 || got[0] != path {
		t.Fatalf("installed roots = %v", got)
	}
	duplicate, err := s.InstallApprovalOption(t.Context(), "cp", option)
	if err != nil || duplicate == nil {
		t.Fatalf("repeat approval rollback=%t error=%v", duplicate != nil, err)
	}
	duplicate()
	if got := s.WriteRoots.SessionWriteRoots("chat", ""); len(got) != 1 {
		t.Fatalf("repeat approval removed the original authority: %v", got)
	}
	undo()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("uncommitted directory remains: %v", err)
	}
	if got := s.WriteRoots.SessionWriteRoots("chat", ""); len(got) != 0 {
		t.Fatalf("rolled-back roots = %v", got)
	}
}

func TestApprovedWriteRootDirectoryFailureLeavesNoGrant(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	first, occupied := filepath.Join(parent, "new"), filepath.Join(parent, "occupied")
	gate, _, writeRT := newPathGateFixture(t)
	s := &Installation{Gate: gate, WriteRoots: writeRT, authorityMu: &sync.Mutex{}}
	option := approvedDirectoryOption(t, parent, first, occupied)
	testutil.FailErr(t, "occupy second approved directory", os.Mkdir(occupied, 0o700))
	if _, err := s.InstallApprovalOption(t.Context(), "cp", option); err == nil {
		t.Fatal("occupied directory unexpectedly installed authority")
	}
	if got := s.WriteRoots.SessionWriteRoots("chat", ""); len(got) != 0 {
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
		grant := hitl.ApprovalGrant{
			ID: fmt.Sprintf("grant-dir-%d", i), Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat",
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryPath,
				Pattern:  canonical,
				Path:     &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: true},
			},
		}
		deltas = append(deltas, hitl.ApprovalAuthorityDelta{
			Kind:              hitl.AuthorityGenericGrant,
			Grant:             &grant,
			CreateDirectories: []hitl.ApprovedWriteRootCreation{{Path: canonical, ParentIdentity: parentID}},
		})
	}
	return hitl.ApprovalOption{Authority: deltas}
}

// TestApprovedWriteRootCreatesNestedParentsAndFileWithRollback verifies D7:
// writing A/B/f with A missing creates A, A/B, and empty f on approval at any
// rung; f's mode follows the umask; rollback removes unchanged entries; an
// entry changed after creation is kept on rollback; restart requires fresh review.
func TestApprovedWriteRootCreatesNestedParentsAndFileWithRollback(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	parentID, err := fspath.EntryIdentity(base)
	testutil.FailErr(t, "identify base", err)

	// Measure process umask.
	probe := filepath.Join(base, "umask-probe")
	pf, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	testutil.FailErr(t, "create umask probe", err)
	testutil.FailErr(t, "close umask probe", pf.Close())
	probeInfo, err := os.Lstat(probe)
	testutil.FailErr(t, "stat umask probe", err)
	wantFileMode := probeInfo.Mode().Perm()
	testutil.FailErr(t, "remove umask probe", os.Remove(probe))

	t.Run("unchanged entries removed on rollback", func(t *testing.T) {
		dirA := filepath.Join(base, "A")
		dirB := filepath.Join(dirA, "B")
		fileF := filepath.Join(dirB, "f")

		g, _, writeRT := newPathGateFixture(t)
		s := &Installation{Gate: g, WriteRoots: writeRT, authorityMu: &sync.Mutex{}}
		delta := hitl.ApprovalAuthorityDelta{
			Kind: hitl.AuthorityGenericGrant,
			Grant: &hitl.ApprovalGrant{
				ID:            "grant-nested",
				Scope:         hitl.ApprovalGrantScopeChat,
				ChatSessionID: "chat",
				Predicate: hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath,
					Pattern:  base,
					Path:     &pathgrant.Path{Path: base, Access: pathgrant.AccessWrite, Tree: true},
				},
			},
			CreateDirectories: []hitl.ApprovedWriteRootCreation{
				{Path: dirA, ParentIdentity: parentID},
				{Path: dirB},
				{Path: fileF, File: true},
			},
		}
		undo, err := s.InstallApprovalOption(t.Context(), "cp-nested", hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{delta}})
		testutil.FailErr(t, "install nested creation", err)

		for _, d := range []string{dirA, dirB} {
			info, err := os.Lstat(d)
			testutil.FailErr(t, "stat dir "+d, err)
			if !info.IsDir() {
				t.Fatalf("%s is not a directory", d)
			}
		}
		info, err := os.Lstat(fileF)
		testutil.FailErr(t, "stat file "+fileF, err)
		if !info.Mode().IsRegular() || info.Size() != 0 {
			t.Fatalf("%s: want empty regular file, got mode=%v size=%d", fileF, info.Mode(), info.Size())
		}
		if info.Mode().Perm() != wantFileMode {
			t.Fatalf("%s mode = %o, want %o (0666 less umask)", fileF, info.Mode().Perm(), wantFileMode)
		}
		if grants := g.ListGrants("chat"); len(grants) != 1 {
			t.Fatalf("installed grants = %d, want 1", len(grants))
		}

		// Restart requires fresh review (simulated with a fresh gate).
		rg, _, rWrite := newPathGateFixture(t)
		restarted := &Installation{Gate: rg, WriteRoots: rWrite, authorityMu: &sync.Mutex{}}
		restoreCtx := hitl.WithRestoringChatGrant(t.Context())
		if _, err := restarted.InstallApprovalOption(restoreCtx, "cp-restore", hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{delta}}); err == nil {
			t.Fatal("restore unexpectedly succeeded without fresh review")
		}

		// Rollback removes f, B, and A because all are unchanged.
		undo()
		if _, err := os.Lstat(dirA); !os.IsNotExist(err) {
			t.Fatalf("dir A still exists after rollback: %v", err)
		}
	})

	t.Run("changed file kept on rollback", func(t *testing.T) {
		dirA := filepath.Join(base, "A2")
		dirB := filepath.Join(dirA, "B")
		fileF := filepath.Join(dirB, "f")

		g, _, writeRT := newPathGateFixture(t)
		s := &Installation{Gate: g, WriteRoots: writeRT, authorityMu: &sync.Mutex{}}
		delta := hitl.ApprovalAuthorityDelta{
			Kind: hitl.AuthorityGenericGrant,
			Grant: &hitl.ApprovalGrant{
				ID:            "grant-nested-2",
				Scope:         hitl.ApprovalGrantScopeChat,
				ChatSessionID: "chat",
				Predicate: hitl.ApprovalGrantPredicate{
					Category: hitl.ApprovalGrantCategoryPath,
					Pattern:  dirA,
					Path:     &pathgrant.Path{Path: dirA, Access: pathgrant.AccessWrite, Tree: true},
				},
			},
			CreateDirectories: []hitl.ApprovedWriteRootCreation{
				{Path: dirA, ParentIdentity: parentID},
				{Path: dirB},
				{Path: fileF, File: true},
			},
		}
		undo, err := s.InstallApprovalOption(t.Context(), "cp-nested-2", hitl.ApprovalOption{Authority: []hitl.ApprovalAuthorityDelta{delta}})
		testutil.FailErr(t, "install nested creation 2", err)

		testutil.FailErr(t, "write to f", os.WriteFile(fileF, []byte("written"), 0o600))
		undo()

		raw, err := os.ReadFile(fileF)
		testutil.FailErr(t, "read changed file after rollback", err)
		if string(raw) != "written" {
			t.Fatalf("changed file contents = %q, want %q", string(raw), "written")
		}
	})
}

// TestNativePathOffersCreateNestedParentsAndFileAtRung0Rung1AndRoot exercises
// the production GrantedPathOffers -> InstallApprovalOption route for writing
// A/B/f with A missing at rung 0 (A/B/f), rung 1 (A/B), and "/".
func TestNativePathOffersCreateNestedParentsAndFileAtRung0Rung1AndRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)

	// Measure process umask.
	probe := filepath.Join(base, "umask-probe")
	pf, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	testutil.FailErr(t, "create umask probe", err)
	testutil.FailErr(t, "close umask probe", pf.Close())
	probeInfo, err := os.Lstat(probe)
	testutil.FailErr(t, "stat umask probe", err)
	wantFileMode := probeInfo.Mode().Perm()
	testutil.FailErr(t, "remove umask probe", os.Remove(probe))

	for _, rungName := range []string{"rung0_file", "rung1_parent", "root_slash"} {
		t.Run(rungName, func(t *testing.T) {
			sub := filepath.Join(base, rungName)
			testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))
			dirA := filepath.Join(sub, "A")
			dirB := filepath.Join(dirA, "B")
			fileF := filepath.Join(dirB, "f")

			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "write", Files: []string{fileF}},
				Scope:      hitl.ActionScope{SessionID: "chat", ProjectID: "proj", ProjectDir: t.TempDir()},
			}
			offers := settings.GrantedPathOffers(action, gate.FileTarget{Path: fileF, Mode: gate.ModeWrite, OutsideRoots: true}, &gate.Decision{Primary: api.GateOutsideRootsWrite}, nil)
			var wantPath string
			switch rungName {
			case "rung0_file":
				wantPath = fileF
			case "rung1_parent":
				wantPath = dirB
			case "root_slash":
				wantPath = string(filepath.Separator)
			}
			var chosen *hitl.ApprovalGrantOffer
			for i := range offers {
				if offers[i].Rung == hitl.ApprovalRungChat && offers[i].Grant.Predicate.Path != nil && offers[i].Grant.Predicate.Path.Path == wantPath {
					chosen = &offers[i]
					break
				}
			}
			if chosen == nil {
				t.Fatalf("missing chat offer for rung %q (%q)", rungName, wantPath)
			}

			store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
			testutil.FailErr(t, "approval store", err)
			inst := &Installation{
				Gate:        settings.NewRuleApprovalGate(store, settingstest.EmptySources()),
				authorityMu: &sync.Mutex{},
			}
			undo, err := inst.InstallApprovalOption(t.Context(), "cp-"+rungName, hitl.GrantOption(*chosen))
			testutil.FailErr(t, "install native offer", err)
			if grants := inst.Gate.ListGrants("chat"); len(grants) != 1 {
				t.Fatalf("installed grants = %d, want 1", len(grants))
			}

			for _, d := range []string{dirA, dirB} {
				info, err := os.Lstat(d)
				testutil.FailErr(t, "stat dir "+d, err)
				if !info.IsDir() {
					t.Fatalf("%s is not a directory", d)
				}
			}
			info, err := os.Lstat(fileF)
			testutil.FailErr(t, "stat file "+fileF, err)
			if !info.Mode().IsRegular() || info.Size() != 0 || info.Mode().Perm() != wantFileMode {
				t.Fatalf("%s: mode=%v size=%d, want empty regular file mode %o", fileF, info.Mode(), info.Size(), wantFileMode)
			}

			// Rollback removes all unchanged created entries.
			undo()
			if _, err := os.Lstat(dirA); !os.IsNotExist(err) {
				t.Fatalf("dir A still exists after rollback: %v", err)
			}
		})
	}
}
