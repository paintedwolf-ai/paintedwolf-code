package gitcmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

type protectedMoveCase struct {
	direction       string
	shape           string
	setup           map[string]string
	mkdirs          []string
	from            string
	to              string
	protected       string
	extraRoot       string
	confinedAllowed bool
}

// TestProtectedMoveMatrix covers direction (out, in, both, parent folder
// containing a protected file) x shape (file, folder) x mover (built-in mv,
// git mv, started program) across both a project root and a worker's copy.
func TestProtectedMoveMatrix(t *testing.T) {
	t.Parallel()

	cases := []protectedMoveCase{
		{
			direction: "out", shape: "file",
			setup: map[string]string{".paintedwolf/approvals.yaml": "rules: []\n"},
			from:  ".paintedwolf/approvals.yaml", to: "old-approvals.yaml",
			protected: ".paintedwolf/approvals.yaml",
		},
		{
			direction: "out", shape: "folder",
			setup: map[string]string{".paintedwolf/approvals.yaml": "rules: []\n"},
			from:  ".paintedwolf", to: "old-pw",
			protected: ".paintedwolf/approvals.yaml",
		},
		{
			direction: "in", shape: "file",
			setup: map[string]string{"staged.yaml": "rules: []\n"}, mkdirs: []string{".paintedwolf"},
			from: "staged.yaml", to: ".paintedwolf/approvals.yaml",
			protected: ".paintedwolf/approvals.yaml",
		},
		{
			direction: "in", shape: "folder",
			setup: map[string]string{"staged/approvals.yaml": "rules: []\n"},
			from:  "staged", to: ".paintedwolf",
			protected: ".paintedwolf/approvals.yaml",
		},
		{
			direction: "both", shape: "file",
			setup: map[string]string{".paintedwolf/approvals.yaml": "rules: []\n"},
			from:  ".paintedwolf/approvals.yaml", to: ".paintedwolf/mcp.yaml",
			protected: ".paintedwolf/approvals.yaml",
		},
		{
			direction: "both", shape: "folder",
			setup: map[string]string{".paintedwolf/rules/deny.yaml": "rules: []\n"},
			from:  ".paintedwolf/rules", to: ".paintedwolf/workflows",
			protected: ".paintedwolf/rules/deny.yaml",
		},
		{
			direction: "parent", shape: "file",
			setup: map[string]string{"pkg/AGENTS.md": "instructions\n"}, mkdirs: []string{"moved"},
			from: "pkg/AGENTS.md", to: "moved/AGENTS.md",
			protected: "pkg/AGENTS.md",
		},
		{
			direction: "parent", shape: "folder",
			setup: map[string]string{"pkg/sub/AGENTS.md": "instructions\n"},
			from:  "pkg", to: "moved-pkg",
			protected:       "pkg/sub/AGENTS.md",
			confinedAllowed: true,
		},
		{
			direction: "nested_root", shape: "folder",
			setup: map[string]string{"ws/proj/.paintedwolf/approvals.yaml": "rules: []\n"},
			from:  "ws/proj", to: "ws/moved-proj",
			protected: "ws/proj/.paintedwolf/approvals.yaml",
			extraRoot: "ws/proj",
		},
	}

	places := []struct {
		name   string
		worker bool
	}{
		{name: "project", worker: false},
		{name: "worker_copy", worker: true},
	}

	for _, place := range places {
		for _, mc := range cases {
			prefix := place.name + "/" + mc.direction + "/" + mc.shape
			t.Run(prefix+"/builtin_mv", func(t *testing.T) {
				t.Parallel()
				runBuiltinMoveCase(t, mc, place.worker)
			})
			t.Run(prefix+"/git_mv", func(t *testing.T) {
				t.Parallel()
				runGitMoveCase(t, mc, place.worker)
			})
			t.Run(prefix+"/started_program", func(t *testing.T) {
				t.Parallel()
				runConfinedMoveCase(t, mc, place.worker)
			})
		}
	}
}

func setupProtectedMoveTree(t *testing.T, root string, mc protectedMoveCase) {
	t.Helper()
	for _, dir := range mc.mkdirs {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755))
	}
	for rel, body := range mc.setup {
		full := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o600))
	}
}

func runBuiltinMoveCase(t *testing.T, mc protectedMoveCase, worker bool) {
	t.Helper()
	h := newApplyHarness(t)
	root := h.root
	setupProtectedMoveTree(t, root, mc)
	tc := h.tc
	if worker {
		projectDir := fspath.CanonicalPath(t.TempDir())
		tc.Source.WorkerBranchRoot, tc.Source.BranchWorkspace = root, tools.BranchWorkspace(writeLegBranch{})
		tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Path: projectDir}}
	}
	if mc.extraRoot != "" {
		tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "nested", Path: filepath.Join(root, filepath.FromSlash(mc.extraRoot))})
	}
	tool := &native.MoveTool{Boundary: nativefixture.Boundary(t)}

	tc.Files.FileChangeReview = nil
	if _, err := tool.Move(t.Context(), native.MoveInput{
		Pairs: []native.FilePair{{From: mc.from, To: mc.to}}, Directories: mc.shape == "folder",
	}, tc); err == nil {
		t.Fatalf("builtin_mv %s -> %s succeeded without approval", mc.from, mc.to)
	}

	var cards [][]tools.FileChange
	tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		cards = append(cards, slices.Clone(changes))
		return nil
	}
	_, err := tool.Move(t.Context(), native.MoveInput{
		Pairs: []native.FilePair{{From: mc.from, To: mc.to}}, Directories: mc.shape == "folder",
	}, tc)
	testutil.FailErr(t, "builtin_mv with approval", err)
	if len(cards) != 1 {
		t.Fatalf("builtin_mv asked %d cards, want 1", len(cards))
	}
	if !cardNames(root, cards[0], mc.protected) {
		t.Fatalf("builtin_mv card omitted protected file %q", mc.protected)
	}
}

func runGitMoveCase(t *testing.T, mc protectedMoveCase, worker bool) {
	t.Helper()
	h := newApplyHarness(t)
	root := h.root
	setupProtectedMoveTree(t, root, mc)
	for rel := range mc.setup {
		h.git("add", "-f", "--", rel)
	}
	h.git("commit", "-m", "seed protected tree")
	if worker {
		projectDir := fspath.CanonicalPath(t.TempDir())
		h.tc.Source.WorkerBranchRoot, h.tc.Source.BranchWorkspace = root, tools.BranchWorkspace(writeLegBranch{})
		h.tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Path: projectDir}}
	}
	if mc.extraRoot != "" {
		h.tc.Source.Roots = append(h.tc.Source.Roots, projectroot.RootRef{ID: "nested", Path: filepath.Join(root, filepath.FromSlash(mc.extraRoot))})
	}

	h.tc.Files.FileChangeReview = nil
	if got := h.exec("git", "mv", "--", mc.from, mc.to); got.err == nil && got.result.Status == 0 {
		t.Fatalf("git mv %s -> %s succeeded without approval", mc.from, mc.to)
	}

	var fsCards [][]tools.FileChange
	h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, c := range changes {
			if c.Preview.Target != tools.FileChangeTargetIndex {
				fsCards = append(fsCards, slices.Clone(changes))
				break
			}
		}
		return nil
	}
	got := h.exec("git", "mv", "--", mc.from, mc.to)
	testutil.FailErr(t, "git mv with approval", got.err)
	if got.result.Status != 0 {
		t.Fatalf("git mv status %d stderr=%q", got.result.Status, got.stderr)
	}
	if len(fsCards) != 1 {
		t.Fatalf("git mv asked %d filesystem cards, want 1", len(fsCards))
	}
	if !cardNames(root, fsCards[0], mc.protected) {
		t.Fatalf("git mv card omitted protected file %q", mc.protected)
	}
}

func runConfinedMoveCase(t *testing.T, mc protectedMoveCase, worker bool) {
	t.Helper()
	if !confine.Available() {
		t.Skip("confinement unavailable on this host")
	}
	self, err := os.Executable()
	testutil.FailErr(t, "os.Executable", err)
	root := fspath.CanonicalPath(t.TempDir())
	setupProtectedMoveTree(t, root, mc)
	fromAbs := filepath.Join(root, filepath.FromSlash(mc.from))
	toAbs := filepath.Join(root, filepath.FromSlash(mc.to))
	var roots []string
	if worker {
		projectDir := fspath.CanonicalPath(t.TempDir())
		var tc tools.ToolContext
		tc.Source.WorkerBranchRoot = root
		tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Path: projectDir}}
		roots = tools.ConfineRootsForAction(tc)
	} else {
		roots = []string{root}
	}
	if mc.extraRoot != "" {
		roots = append(roots, filepath.Join(root, filepath.FromSlash(mc.extraRoot)))
	}
	c := confine.Confinement{Roots: roots, Network: confine.NetworkDeny}
	cmd, cleanup, err := confinetest.Command(t.Context(), self, "/bin/mv", []string{fromAbs, toAbs}, c)
	testutil.FailErr(t, "confinetest.Command", err)
	defer cleanup()
	out, runErr := cmd.CombinedOutput()
	if mc.confinedAllowed {
		if runErr != nil {
			t.Fatalf("confined mv %s -> %s failed unexpectedly: %v (%s)", fromAbs, toAbs, runErr, out)
		}
		movedProtected := filepath.Join(toAbs, "sub", "AGENTS.md")
		if _, statErr := os.Lstat(movedProtected); statErr != nil {
			t.Fatalf("moved protected file %s missing: %v", movedProtected, statErr)
		}
		return
	}
	if runErr == nil {
		t.Fatalf("confined mv %s -> %s succeeded unexpectedly: %s", fromAbs, toAbs, out)
	}
	if _, statErr := os.Lstat(fromAbs); statErr != nil {
		t.Fatalf("source %s missing after refused confined mv: %v", fromAbs, statErr)
	}
}

func cardNames(root string, changes []tools.FileChange, wantRel string) bool {
	for _, change := range changes {
		for _, p := range []string{change.Path, change.FromPath} {
			if rel, err := filepath.Rel(root, p); err == nil && filepath.ToSlash(rel) == wantRel {
				return true
			}
		}
	}
	return false
}
