//go:build linux || darwin

package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/sys/unix"
)

func TestKeepWorkerMergesIndependentText(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		for _, scenario := range []string{"mode", "attribute", "both", "clean", "syntax"} {
			if scenario == "attribute" && kind == "live" {
				continue
			}
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				const rel = "fields.go"
				const base = "package main\nvar a = 1\n// first\n// middle\n// last\nvar b = 2\n"
				worker := strings.Replace(base, "a = 1", "a = 3", 1)
				project := strings.Replace(base, "b = 2", "b = 4", 1)
				want := strings.Replace(worker, "b = 2", "b = 4", 1)
				switch scenario {
				case "both":
					project = strings.Replace(base, "a = 1", "a = 5", 1)
					want = worker
				case "syntax":
					worker = strings.Replace(base, "var a", "/* var a", 1) + "*/\n"
					project = strings.Replace(base, "middle", "*/ broken", 1)
					want = project
				}
				source := t.TempDir()
				path := filepath.Join(source, rel)
				testutil.FailErr(t, "base", os.WriteFile(path, []byte(base), 0644))
				testutil.FailErr(t, "base mode", os.Chmod(path, 0644))
				selector := fixtureMountedSelector()
				if kind == "live" {
					selector = nil
				}
				f := layeredWorkerAt(t, selector, source, workspace.Filesystem{})
				if kind == "live" {
					f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
				}
				task := f.claim(t)
				w := workerFolder{t: t, root: task.WorkspaceRoot}
				mode := os.FileMode(0750)
				if kind == "live" {
					w.writeBytes(rel, []byte(worker))
					testutil.FailErr(t, "worker mode", os.Chmod(filepath.Join(w.root, rel), mode))
					f.completeUnsealed(t, task)
				} else {
					w.view = requireMountedView(t, f.selector, w.root)
					f.completeWithChange(t, task, func() {
						w.writeBytes(rel, []byte(worker))
						_, err := w.view.Core.SetAttr(w.path(rel), layeredfs.SetAttrRequest{Mode: &mode})
						testutil.FailErr(t, "worker mode", err)
						if scenario == "attribute" {
							testutil.FailErr(t, "worker field", w.view.Core.SetXattr(w.path(rel), "user.choice", []byte("worker"), false))
						}
					})
				}
				testutil.FailErr(t, "project", os.WriteFile(path, []byte(project), 0644))
				if scenario == "attribute" {
					testutil.FailErr(t, "project field", unix.Lsetxattr(path, "user.choice", []byte("project"), 0))
				} else if scenario != "clean" {
					testutil.FailErr(t, "project mode", os.Chmod(path, 0600))
				}
				result, err := newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: rel, Action: api.WorkerPromoteResolutionActionKeepTheirs}}})
				if scenario == "syntax" {
					overlayRequireRejectCode(t, err, policycode.OverlayPromoteSyntaxUnhealthy.String())
					mode = 0600
				} else if err != nil || result.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("landing %v %v", result.Status, err)
				}
				assertFileHolds(t, path, want)
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != mode {
					t.Fatalf("file mode %v want %v: %v", info, mode, err)
				}
				if scenario == "attribute" {
					buf := make([]byte, 20)
					n, err := unix.Lgetxattr(path, "user.choice", buf)
					if err != nil || string(buf[:n]) != "worker" {
						t.Fatalf("attribute %v %v", buf, err)
					}
				}
			})
		}
	}
}

func BenchmarkLiveTextLanding(b *testing.B) {
	body := func(letter string) []byte {
		return []byte(strings.Repeat(strings.Repeat(letter, 63)+"\n", promoteConflictMaxFileBytes/64))
	}
	base := body("a")
	manifest := testbaseline.FromFiles(b, "primary", map[string]testbaseline.File{"item": {Content: string(base)}})
	reader, err := workspacebaseline.Open(b.Context(), manifest, workspacebaseline.ContentStore(manifest))
	testutil.FailErr(b, "open baseline", err)
	defer func() { _ = reader.Close() }()
	for _, kind := range []string{"few", "all"} {
		b.Run(kind, func(b *testing.B) {
			ours, theirs := body("b"), body("c")
			if kind == "few" {
				copy(ours[64:], base[64:])
				copy(theirs[:len(base)-64], base[:len(base)-64])
			}
			project := promotePrimarySnapshot{content: ours, exists: true}
			live := &liveLanding{project: project, worker: promotePrimarySnapshot{content: theirs, exists: true}}
			b.ReportAllocs()
			for b.Loop() {
				v := assessFileContent(b.Context(), "item", reader, project, live, theirs, true)
				if v.unread || v.conflict.Reason == api.WorkerPromoteReasonArtifact {
					b.Fatal("did not compare text")
				}
			}
		})
	}
}
