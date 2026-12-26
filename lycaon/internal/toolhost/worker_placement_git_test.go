//go:build (darwin || linux) && !race

package toolhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/denialprobe"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerGitAcrossVolumes(t *testing.T) {
	for _, placement := range []string{"local", "placed"} {
		t.Run(placement, func(t *testing.T) {
			volume, ran := testvolume.Shared(t, testvolume.Movable)
			if ran {
				return
			}
			var source *testvolume.Volume
			if placement == "placed" {
				source = volume
			}
			w := workerFolderOn(t, false, source, workspace.Filesystem{CloneFile: testvolume.CopyAsClone})
			state := enginepaths.WorkerBranchesRootUnder(os.Getenv("LYCAON_CONFIG_DIR"))
			if (enginepaths.WorkerBranchesRootOf(w.root) == state) != (source == nil) {
				t.Fatalf("worker at %q, expected %s with state %q", w.root, placement, state)
			}
			peer := func(dir, job string) string {
				testutil.FailErr(t, "write peer source", os.WriteFile(filepath.Join(dir, "source"), []byte("peer"), 0o600))
				b, err := w.manager.CreateWorkerWorkspace(t.Context(), dir, job)
				testutil.FailErr(t, "prepare peer", err)
				t.Cleanup(func() {
					testutil.FailErr(t, "destroy peer", w.manager.DestroyWorkerWorkspace(t.Context(), b))
				})
				return b.Root
			}
			local := peer(t.TempDir(), "local-peer")
			remote := peer(volume.Dir(t, "other"), "placed-peer")
			placed := enginepaths.WorkerBranchesRootOf(remote)
			if placed == "" || placed == state || enginepaths.WorkerBranchesRootOf(local) != state {
				t.Fatalf("misplaced peers: %s and %s", local, remote)
			}
			// Only the state folder holds the host's stores. Build a decoy exclusively on the test volume.
			decoy := filepath.Join(placed, ".adapter")
			testutil.FailErr(t, "make decoy", os.Mkdir(decoy, 0o700))
			t.Cleanup(func() { testutil.FailErr(t, "remove decoy", os.RemoveAll(decoy)) })
			project := filepath.Base(filepath.Dir(w.root))
			w.checkFolderAccess([]accessCase{
				{"workspace", w.root, true, true},
				{"state-peer", local, false, false},
				{"placed-peer", remote, false, false},
				{"state-private", privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(state)), true, false},
				{"state-runtime", adapter.RetainedGitObjectsDir(filepath.Join(state, ".adapter", project)), true, false},
				{"unused-private", privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(placed)), false, false},
				{"unused-runtime", adapter.RetainedGitObjectsDir(filepath.Join(decoy, project)), false, false},
			})
			if got := w.run("git show HEAD:main.go"); got != "package main\n" {
				t.Fatalf("initial contents = %q", got)
			}
			w.commitIn(w.root, "added")
			if got := w.run("git show HEAD~1:main.go"); got != "package main\n" {
				t.Fatalf("inherited contents = %q", got)
			}
		})
	}
}

type accessCase struct {
	name, folder string
	read, write  bool
}

func (w *workerFolder) checkFolderAccess(cases []accessCase) {
	t := w.t
	t.Helper()
	var steps []denialprobe.Step
	for _, c := range cases {
		testutil.FailErr(t, "make fixture directory", os.MkdirAll(c.folder, 0o700))
		control, err := os.CreateTemp(c.folder, "access-*")
		testutil.FailErr(t, "create fixture", err)
		defer func() { testutil.FailErr(t, "remove fixture", os.Remove(control.Name())) }()
		_, err = control.WriteString("control")
		testutil.FailErr(t, "write fixture", err)
		testutil.FailErr(t, "close fixture", control.Close())
		steps = append(steps,
			denialprobe.Step{Kind: denialprobe.ReadFile, Path: control.Name()},
			denialprobe.Step{Kind: denialprobe.OverwriteFile, Path: control.Name()},
			denialprobe.Step{Kind: denialprobe.CreateFile, Path: control.Name() + ".new"})
	}
	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	plan, err := denialprobe.Encode(steps)
	testutil.FailErr(t, "encode controls", err)
	out, _ := w.program.RunToCompletion(t, "external -- "+strconv.Quote(self)+" "+denialprobe.Flag+" '"+strings.ReplaceAll(plan, "'", "'\\''")+"'")
	if out.State != api.CommandProgramStateCompleted || out.Refusal != nil || out.Status != 0 {
		t.Fatalf("launch: state=%s status=%d refusal=%+v stderr=%q", out.State, out.Status, out.Refusal, out.Stderr)
	}
	decoder := json.NewDecoder(strings.NewReader(out.Stderr))
	for i, step := range steps {
		var result denialprobe.Result
		if err := decoder.Decode(&result); err != nil || result.Step != step {
			t.Fatalf("control %d: %+v, %v, output %q", i, result, err, out.Stderr)
		}
		c := cases[i/3]
		allow := c.write
		if step.Kind == denialprobe.ReadFile {
			allow = c.read
		}
		t.Logf("%s %s errno=%d", c.name, step.Kind, result.Errno)
		if allow && !result.Succeeded() || !allow && !result.Denied() {
			t.Errorf("%s %s allowed=%t, errno=%d", c.name, step.Kind, allow, result.Errno)
		}
	}
}
