package gitcmd

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWithRepoRootKeepsAttachedPolicyScope(t *testing.T) {
	primary := projectroot.RootRef{ID: "primary", Path: t.TempDir(), IsPrimary: true}
	linked := projectroot.RootRef{ID: "linked", Path: t.TempDir()}
	roots := []projectroot.RootRef{primary, linked}
	tc := tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: primary.ID}}

	scoped, err := withRepoRoot(tc, linked.Path)
	testutil.FailErr(t, "select attached repository", err)
	if scoped.Source.ActiveRootID != linked.ID || !slices.Equal(scoped.Source.Roots, roots) {
		t.Fatalf("scoped Git context = %+v, want original roots and active ID %q", scoped.Source, linked.ID)
	}
	want := agentpolicy.Target{RootID: linked.ID, Path: filepath.Join(linked.Path, "shared.txt"), Mutation: true}
	var checked []agentpolicy.Target
	ctx := tools.WithAgentPolicy(t.Context(), func(_ context.Context, targets []agentpolicy.Target) error {
		checked = append(checked, targets...)
		return nil
	})
	testutil.FailErr(t, "review Git path", scoped.CheckScopePolicy(ctx, scoped.Source.ActiveRootID, "shared.txt", true))
	if !slices.Equal(checked, []agentpolicy.Target{want}) {
		t.Fatalf("Git policy checks = %+v, want %+v", checked, want)
	}
}

func TestWorkerGitPolicyUsesTheAddressedProject(t *testing.T) {
	primary := projectroot.RootRef{ID: "primary", Path: t.TempDir(), IsPrimary: true}
	linked := projectroot.RootRef{ID: "linked", Path: t.TempDir()}
	branch := t.TempDir()
	for _, roots := range [][]projectroot.RootRef{{primary}, {primary, linked}} {
		tc := tools.ToolContext{Source: tools.InvocationSource{Roots: slices.Clone(roots), ActiveRootID: primary.ID, WorkerBranchRoot: branch}}
		for _, root := range roots {
			rel, _, err := projectroot.WorkerBranchRelative(roots, root.ID, ".")
			testutil.FailErr(t, "branch layout", err)
			dir := filepath.Join(branch, rel)
			scoped, err := withRepoRoot(tc, dir)
			testutil.FailErr(t, "address project", err)
			if scoped.Source.ActiveRootID != root.ID || !slices.Equal(scoped.Source.Roots, roots) || scoped.Source.WorkerBranchRoot != branch {
				t.Fatalf("workspace changed for %s: %+v", dir, scoped.Source)
			}
			var checked []agentpolicy.Target
			ctx := tools.WithAgentPolicy(t.Context(), func(_ context.Context, targets []agentpolicy.Target) error {
				checked = append(checked, targets...)
				return nil
			})
			testutil.FailErr(t, "check worker file", scoped.CheckPathPolicy(ctx, filepath.Join(dir, "draft"), true))
			want := agentpolicy.Target{RootID: root.ID, Path: filepath.Join(root.Path, "draft"), Mutation: true}
			if !slices.Equal(checked, []agentpolicy.Target{want}) {
				t.Fatalf("policy checked %+v, want %+v", checked, want)
			}
		}
		if _, err := withRepoRoot(tc, t.TempDir()); err == nil {
			t.Fatal("unrelated directory became the worker's repository")
		}
	}
}

// A repository outside the attached folders, such as a clone in scratch, never
// passes for the project: not its history, its instructions or its write roots.
func TestGitOutsideTheFoldersIsNotTheProject(t *testing.T) {
	project := projectroot.RootRef{ID: "project", Path: t.TempDir(), IsPrimary: true}
	for name, roots := range map[string][]projectroot.RootRef{"one folder": {project}, "two folders": {project, {ID: "linked", Path: t.TempDir()}}} {
		t.Run(name, func(t *testing.T) {
			clone := t.TempDir()
			outside := projectroot.RootRef{ID: "outside", Path: projectroot.OutsidePath, Outside: true}
			tc := tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: project.ID, OutsideRoot: outside}}
			scoped, err := withRepoRoot(tc, clone)
			testutil.FailErr(t, "address the clone", err)
			if scoped.ActiveRootPath() != clone || !slices.Equal(slices.Compact(tools.ConfineRootsForAction(scoped)), slices.Compact(tools.ConfineRootsForAction(tc))) {
				t.Fatalf("Git works in %q with write roots %v", scoped.ActiveRootPath(), tools.ConfineRootsForAction(scoped))
			}
			ctx := tools.WithAgentPolicy(t.Context(), func(_ context.Context, targets []agentpolicy.Target) error {
				t.Fatalf("project instructions asked about %+v", targets)
				return nil
			})
			for _, rel := range []string{"file.txt", "AGENTS.md"} {
				path := filepath.Join(clone, rel)
				testutil.FailErr(t, "check project instructions", scoped.CheckPathPolicy(ctx, path, true))
				if _, policy := scoped.AgentPolicyTarget(path); policy {
					t.Errorf("%s counts as the project's instructions", rel)
				}
				if root, _, ok := scoped.RecordedLocation(path); ok && root.ID != outside.ID {
					t.Errorf("%s is recorded in %q", rel, root.ID)
				}
			}
			if _, policy := scoped.AgentPolicyTarget(filepath.Join(project.Path, "AGENTS.md")); !policy {
				t.Error("the project's instructions lost their review")
			}
		})
	}
}
