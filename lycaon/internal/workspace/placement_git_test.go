//go:build darwin || linux

package workspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testvolume"
)

func TestPlacedGitRepositoriesSurviveRebuild(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	roots := []projectroot.RootRef{
		{ID: "primary", Label: "project", Path: volume.Dir(t, "project"), IsPrimary: true},
		{ID: "library", Label: "library", Path: volume.Dir(t, "library")},
	}
	repos := map[string]string{}
	for _, root := range roots {
		writeTree(t, root.Path, map[string]string{"source": root.ID})
		gittest.InitCommit(t, root.Path, root.ID)
		dir, err := projectroot.BranchDirForID(root.ID)
		testutil.FailErr(t, "resolve worker root", err)
		repos[dir] = root.ID
		if root.IsPrimary {
			nested := filepath.Join(root.Path, "nested")
			writeTree(t, nested, map[string]string{"source": "nested"})
			gittest.InitCommit(t, nested, "nested")
			repos[filepath.Join(dir, "nested")] = "nested"
		}
	}
	ctx := t.Context()
	binding, _, err := f.mgr.CreateWorkerBranch(ctx, roots, "primary", "volume-git")
	testutil.FailErr(t, "prepare repositories", err)
	root := binding.Root
	checkRepos := func(root string) {
		t.Helper()
		same, err := fspath.SameFilesystem(root, f.state)
		testutil.FailErr(t, "compare branch and state volumes", err)
		if same {
			t.Fatal("branch was not placed on the second filesystem")
		}
		meta := enginepaths.MetaDirForBranchRoot(root)
		for dir, want := range repos {
			repo := filepath.Join(root, dir)
			same, err := fspath.SameFilesystem(meta, filepath.Join(repo, ".git"))
			testutil.FailErr(t, "compare placed metadata and Git volumes", err)
			if !same {
				t.Fatalf("metadata %q and repository %q are on different filesystems", meta, repo)
			}
			if got := strings.TrimSpace(gittest.Run(t, repo, "show", "HEAD:source")); got != want {
				t.Fatalf("repository %s contains %q, want %q", dir, got, want)
			}
		}
	}
	checkRepos(root)
	testutil.FailErr(t, "destroy placed branch", f.mgr.DestroyWorkerWorkspace(ctx, binding))

	// Start from a checkpoint made on the data volume. Recover onto a new
	// placement with the same project and job identities.
	local := newPlacementFixture(t, Filesystem{CloneFile: func(string, string) (bool, error) { return false, nil }})
	original, _, err := local.mgr.CreateWorkerBranch(ctx, roots, "primary", "volume-rebuild")
	testutil.FailErr(t, "prepare local branch", err)
	dir, err := projectroot.BranchDirForID("library")
	testutil.FailErr(t, "resolve library", err)
	edit := filepath.Join(dir, "source")
	testutil.FailErr(t, "edit library", os.WriteFile(filepath.Join(original.Root, edit), []byte("changed"), 0o644))
	_, err = PublishBranchCheckpoint(ctx, original.Root)
	testutil.FailErr(t, "publish local checkpoint", err)
	testutil.FailErr(t, "evict branch", local.mgr.EvictWorkerBranch(ctx, original.Root))
	next := NewManager(local.mgr.branchRoot, platform.NewSelector(platform.Config{}), Filesystem{CloneFile: testvolume.CopyAsClone})
	placement, err := next.decidePlacement(ctx, roots, roots)
	testutil.FailErr(t, "choose recovery placement", err)
	target := enginepaths.JobBranchDir(placement.Base, roots[0].Path, original.ID)
	_, err = next.createPlacedSkeleton(ctx, original.Root, target, SandboxLayout{Roots: roots}, original.ID, placement)
	testutil.FailErr(t, "place recovery metadata", err)
	rebuilt, err := next.RebuildRecoveredBranch(ctx, target, original.ID)
	testutil.FailErr(t, "rebuild branch", err)
	if !rebuilt {
		t.Fatal("checkpoint was not used")
	}
	checkRepos(target)
	if body, err := os.ReadFile(filepath.Join(target, edit)); err != nil || string(body) != "changed" {
		t.Fatalf("recovered library edit = %q, %v", body, err)
	}
	testutil.FailErr(t, "destroy rebuilt branch", next.DestroyWorkerWorkspace(ctx, &Binding{ID: original.ID, Root: target}))
}

type stopBeforeGitInstall struct {
	adapter.Adapter
	record string
}

const seedPreparedExit = 73

func (a stopBeforeGitInstall) Prepare(ctx context.Context, req adapter.PrepareRequest) (*adapter.PreparedView, error) {
	view, err := a.Adapter.Prepare(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, repo := range view.SeededGitRepos {
		if err := os.WriteFile(a.record, []byte(repo.PrivateMetaDir), 0o600); err != nil {
			return nil, err
		}
		// Leave the placement exactly as an engine exit before adoption would.
		os.Exit(seedPreparedExit)
	}
	return view, nil
}

func TestPlacedGitPreparationRestartsBeforeInstall(t *testing.T) {
	const job = "interrupted-git"
	if state := os.Getenv("PW_GIT_SEED_TEST_STATE"); state != "" {
		selector := platform.NewSelector(platform.Config{})
		selector.MaterializedAdapter = stopBeforeGitInstall{selector.MaterializedAdapter, filepath.Join(state, "seed-path")}
		mgr := NewManager(enginepaths.WorkerBranchesRootUnder(state), selector, Filesystem{CloneFile: testvolume.CopyAsClone})
		_, err := mgr.CreateWorkerWorkspace(t.Context(), os.Getenv("PW_GIT_SEED_TEST_PROJECT"), job)
		t.Fatalf("worker did not stop before install: %v", err)
	}

	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "source")
	writeTree(t, project, map[string]string{"file": "first"})
	gittest.InitCommit(t, project, "first")
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	exe, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestPlacedGitPreparationRestartsBeforeInstall$")
	cmd.Env = append(os.Environ(), "PW_GIT_SEED_TEST_STATE="+f.state, "PW_GIT_SEED_TEST_PROJECT="+project)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != seedPreparedExit {
		t.Fatalf("interrupted preparation: %v, %s", err, out)
	}
	raw, err := os.ReadFile(filepath.Join(f.state, "seed-path"))
	testutil.FailErr(t, "locate interrupted seed", err)
	seed := string(raw)
	_, err = os.Stat(filepath.Join(seed, "HEAD"))
	testutil.FailErr(t, "read interrupted seed", err)
	writeTree(t, project, map[string]string{"file": "second"})
	gittest.CommitAll(t, project, "second")

	_, err = f.mgr.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "recover on restart", err)
	binding, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, job)
	testutil.FailErr(t, "restart preparation", err)
	meta := enginepaths.MetaDirForBranchRoot(binding.Root)
	if !fspath.NewRootMatcher(meta).Contains(seed) {
		t.Fatalf("seed %q was outside placed metadata %q", seed, meta)
	}
	if _, err := os.Lstat(seed); !os.IsNotExist(err) {
		t.Fatalf("interrupted seed still present: %v", err)
	}
	if got := strings.TrimSpace(gittest.Run(t, binding.Root, "show", "HEAD:file")); got != "second" {
		t.Fatalf("worker used stale repository: %q", got)
	}
	testutil.FailErr(t, "destroy restarted branch", f.mgr.DestroyWorkerWorkspace(t.Context(), binding))
}

func TestPlacedGitRejectsSplitPlacementWithoutRemovingAnotherSeed(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	source := t.TempDir()
	writeTree(t, source, map[string]string{"file": "contents"})
	gittest.InitCommit(t, source, "source")
	meta := volume.Dir(t, "metadata")
	adp := adapter.NewEagerCopyAdapter()
	req := adapter.PrepareRequest{
		ViewID: "kept", RuntimeDir: t.TempDir(), PristineDir: filepath.Join(meta, "kept"),
		TargetRootDirs: map[string]string{"one": volume.Dir(t, "one")},
		Grants:         []adapter.RootGrant{{RootID: "one", SourcePath: source, IsPrimary: true}},
	}
	view, err := adp.Prepare(t.Context(), req)
	testutil.FailErr(t, "prepare first repository", err)
	seed := view.SeededGitRepos["one:."].PrivateMetaDir
	before := volumeListing(t, meta)
	req.ViewID = "split"
	req.PristineDir = filepath.Join(meta, "split")
	req.TargetRootDirs = map[string]string{"one": t.TempDir()}
	_, err = adp.Prepare(t.Context(), req)
	var refusal *adapter.AdapterError
	if !errors.As(err, &refusal) || refusal.ReasonCode != adapter.ReasonInvalidSelection {
		t.Fatalf("split placement: %v", err)
	}
	req.ViewID = "failed"
	req.PristineDir = filepath.Join(meta, "failed")
	req.TargetRootDirs = map[string]string{"one": volume.Dir(t, "other")}
	fail := errors.New("seed interrupted")
	req.SeedGitInit = func(context.Context, adapter.SeedGitRepoSpec) (adapter.SeedGitInitResult, error) {
		return adapter.SeedGitInitResult{}, fail
	}
	if _, err := adp.Prepare(t.Context(), req); !errors.Is(err, fail) {
		t.Fatalf("interrupted seed: %v", err)
	}
	if after := volumeListing(t, meta); !maps.Equal(before, after) {
		t.Fatalf("metadata before and after failed preparation: %v, %v", before, after)
	}
	_, err = os.Stat(filepath.Join(seed, "HEAD"))
	testutil.FailErr(t, "read surviving repository", err)
	_, err = adp.Release(t.Context(), view.ViewID)
	testutil.FailErr(t, "release first repository", err)
	if _, err := os.Lstat(seed); !os.IsNotExist(err) {
		t.Fatalf("released seed remains: %v", err)
	}
}
