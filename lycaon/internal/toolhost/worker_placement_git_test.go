//go:build (darwin || linux) && !race

package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/denialprobe"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestWorkerGitAcrossVolumes(t *testing.T) {
	for _, placement := range []string{"local", "placed"} {
		t.Run(placement, func(t *testing.T) {
			var volume *testvolume.Volume
			if placement == "placed" {
				v, ran := testvolume.Shared(t, testvolume.Movable)
				if ran {
					return
				}
				volume = v
			}
			w := workerFolderOn(t, false, volume)
			state := enginepaths.WorkerBranchesRootUnder(os.Getenv("LYCAON_CONFIG_DIR"))
			base := enginepaths.WorkerBranchesRootOf(w.root)
			if (base == state) != (volume == nil) {
				t.Fatalf("worker at %q, expected %s with state %q", base, placement, state)
			}
			var tc tools.ToolContext
			w.program.Configure(&tc)
			req := hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tc, nil))
			view := req.View
			box, ok := confine.DefaultConfinement(req)
			if !ok {
				t.Fatal("no worker confinement")
			}
			for _, dir := range []string{base, state} {
				peer := filepath.Join(dir, filepath.Base(filepath.Dir(w.root)), "peer")
				objects := privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(dir))
				folders := []string{peer}
				if dir == state {
					folders = append(folders, objects)
				}
				for _, folder := range folders {
					testutil.FailErr(t, "create test folder", os.MkdirAll(folder, 0o700))
					file := filepath.Join(folder, "read-control")
					testutil.FailErr(t, "create control", os.WriteFile(file, []byte("control"), 0o600))
					results, err := viewconfine.Launch(t.Context(), box, w.root, []denialprobe.Step{{Kind: denialprobe.ReadFile, Path: file}})
					testutil.FailErr(t, "probe worker boundary", err)
					want := folder == objects && dir == state
					if len(results) != 1 || want && results[0].Errno != 0 || !want && !results[0].Denied() {
						t.Errorf("read %q, want permitted=%t, got %+v under %+v", folder, want, results, view)
					}
					testutil.FailErr(t, "remove control", os.Remove(file))
					if folder == peer {
						testutil.FailErr(t, "remove synthetic peer", os.Remove(peer))
					}
				}
				if base == state {
					break
				}
			}
			if volume != nil {
				return
			}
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
