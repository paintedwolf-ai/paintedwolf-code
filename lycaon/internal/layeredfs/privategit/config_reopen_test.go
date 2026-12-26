package privategit

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

const oldPrivateDefaults = "[core]\n\tbare = false\n\tlogallrefupdates = true\n\tcheckStat = minimal\n\ttrustctime = false\n[gc]\n\tauto = 0\n"

func TestMountedConfigAcrossRestarts(t *testing.T) {
	const worker = "# note\n[worker]\n\tvalue = local\n[core]\n\tcheckStat = default\n"
	for _, tc := range []struct{ name, input, want string }{
		{"host and worker", oldPrivateDefaults + worker, privateGitBaseConfig + worker},
		{"with BOM", "\uFEFF" + oldPrivateDefaults, "\uFEFF" + privateGitBaseConfig},
		{"indented by worker", "  " + oldPrivateDefaults, ""},
		{"one default edited", strings.Replace(oldPrivateDefaults, "minimal", "default", 1), ""},
		{"worker settings", worker + "[core]\n\tcheckStat = minimal\n\ttrustctime = false\n", ""},
		{"continued value", "[worker]\n\tvalue = text\\\n" + oldPrivateDefaults, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trunk, backing := t.TempDir(), t.TempDir()
			testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(trunk, "file"), []byte("base"), 0o600))
			gittest.InitCommit(t, trunk, "base")
			config := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config"}
			open := func() *layeredfs.Core {
				mgr := newTestManager(t, backing)
				core := newMountedViewWithManager(t, mgr, "restart", trunk)
				view, err := getManagedView(mgr, "restart")
				testutil.FailErr(t, "find mounted view", err)
				view.kernelMounted = true
				return core
			}
			core := open()
			_, err := core.WriteFile(config, []byte(tc.input), 0o600)
			testutil.FailErr(t, "install worker config", err)
			if tc.want == "" {
				tc.want = tc.input
			}
			for range 2 {
				got, err := open().ReadFile(config)
				testutil.FailErr(t, "reopen mounted config", err)
				if string(got) != tc.want {
					t.Fatalf("reopened config = %q, want %q", got, tc.want)
				}
			}
		})
	}
}

func TestReopenWaitsForConfigWriter(t *testing.T) {
	trunk, backing := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(trunk, "file"), []byte("base"), 0o600))
	gittest.InitCommit(t, trunk, "base")
	open := func() *layeredfs.Core {
		return newMountedViewWithManager(t, newTestManager(t, backing), "locked", trunk)
	}
	config := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config"}
	lock := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/config.lock"}
	first := open()
	_, err := first.WriteFile(config, []byte(oldPrivateDefaults), 0o600)
	testutil.FailErr(t, "install prior config", err)
	_, err = first.WriteFile(lock, []byte("pending"), 0o600)
	testutil.FailErr(t, "start worker write", err)
	next := open()
	if _, err := next.ReadFile(config); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("reopen during worker config write = %v", err)
	}
	got, err := first.ReadFile(lock)
	if err != nil || string(got) != "pending" {
		t.Fatalf("worker lock = %q, %v", got, err)
	}
	got, err = first.ReadFile(config)
	if err != nil || string(got) != oldPrivateDefaults {
		t.Fatalf("contended config = %q, %v", got, err)
	}
}

func TestConfigRepairRefusesChangedTarget(t *testing.T) {
	base := t.TempDir()
	gitDir := filepath.Join(base, ".git")
	testutil.FailErr(t, "create Git directory", os.Mkdir(gitDir, 0o700))
	path := filepath.Join(gitDir, "config")
	testutil.FailErr(t, "install old config", os.WriteFile(path, []byte(oldPrivateDefaults), 0o600))
	dir, err := os.OpenRoot(gitDir)
	testutil.FailErr(t, "open Git directory", err)
	defer func() { _ = dir.Close() }()
	raw, info, err := readBoundedRegularFromRoot(dir, "config", maxGitMetadataBytes)
	testutil.FailErr(t, "observe config", err)
	const update = oldPrivateDefaults + "# concurrent change\n"
	testutil.FailErr(t, "change config in place", os.WriteFile(path, []byte(update), 0o600))
	loc := fseffect.Location{Root: base, Rel: filepath.Join(".git", "config")}
	err = replacePrivateConfig(dir, loc, info, raw, []byte(privateGitBaseConfig))
	if !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("replace with stale observation = %v", err)
	}
	outside := filepath.Join(t.TempDir(), "config")
	testutil.FailErr(t, "move config outside", os.Rename(path, outside))
	testutil.FailErr(t, "link config outside", os.Symlink(outside, path))
	if err := repairPrivateConfig(base, ".git"); !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("repair through link = %v", err)
	}
	got, err := os.ReadFile(outside)
	testutil.FailErr(t, "read worker config", err)
	if string(got) != update {
		t.Fatalf("worker config changed to %q", got)
	}
}

func TestInstalledRepoCannotRepairNeighborConfig(t *testing.T) {
	backing := t.TempDir()
	mgr := newTestManager(t, backing)
	worker, other := filepath.Join(backing, "worker"), filepath.Join(backing, "other")
	testutil.FailErr(t, "create worker", os.Mkdir(worker, 0o700))
	testutil.FailErr(t, "create neighbor", os.MkdirAll(filepath.Join(other, ".git"), 0o700))
	config := filepath.Join(other, ".git", "config")
	testutil.FailErr(t, "install neighbor config", os.WriteFile(config, []byte(oldPrivateDefaults), 0o600))
	err := mgr.AdoptMaterializedView(t.Context(), MaterializedViewBinding{
		ViewID: "restart", WorkerID: "worker", TrunkDir: t.TempDir(), WorktreeDir: worker,
		Installed: []MaterializedRepoAt{{RepoRel: "../other"}},
	})
	if !errors.Is(err, ErrUnauthorizedGitTarget) {
		t.Fatalf("adopt neighboring repository = %v", err)
	}
	got, err := os.ReadFile(config)
	testutil.FailErr(t, "read neighbor config", err)
	if string(got) != oldPrivateDefaults {
		t.Fatalf("neighbor config changed to %q", got)
	}
}
