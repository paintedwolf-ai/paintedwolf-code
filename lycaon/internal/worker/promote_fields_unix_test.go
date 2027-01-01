//go:build linux || darwin

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
	"golang.org/x/sys/unix"
)

// Choosing the worker's version lands exactly that, whatever the project changed beside it and
// whatever the worker started from.
func TestKeepTheirsLandsTheWorkersVersion(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		for _, scenario := range []string{"mode", "attribute", "both", "clean", "syntax", "only mode", "binary start", "large start", "project mode"} {
			if scenario == "attribute" && kind == "live" {
				continue
			}
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				const rel = "fields.go"
				base := "package main\nvar a = 1\n// first\n// middle\n// last\nvar b = 2\n"
				worker := strings.Replace(base, "a = 1", "a = 3", 1)
				project := strings.Replace(base, "b = 2", "b = 4", 1)
				mode := os.FileMode(0750)
				switch scenario {
				case "both":
					project = strings.Replace(base, "a = 1", "a = 5", 1)
				case "syntax":
					worker = strings.Replace(base, "var a", "/* var a", 1) + "*/\n"
					project = strings.Replace(base, "middle", "*/ broken", 1)
				case "only mode":
					worker = base
				case "binary start":
					base = "\x89PNG\x00\n"
				case "large start":
					base = strings.Repeat("x", promoteConflictMaxFileBytes+1)
				case "project mode":
					project, mode = strings.Replace(base, "a = 1", "a = 5", 1), 0644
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
				svc := newMergeServiceForFixture(t, f)
				preview, err := svc.PreviewForSession(t.Context(), "", task.ID, PromoteDetailHunks, nil)
				testutil.FailErr(t, "preview", err)
				for _, conflict := range preview.Conflicts {
					if conflict.Reason == api.WorkerPromoteReasonUnreadable {
						t.Errorf("readable versions are called %q: %v", conflict.Reason, conflict.Summary)
					}
				}
				result, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: rel, Action: api.WorkerPromoteResolutionActionKeepTheirs}}})
				if err != nil || result.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("landing %v %v", result.Status, err)
				}
				assertFileHolds(t, path, worker)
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

// A file that both sides added keeps the permissions of the version that lands.
func TestAddedFileLandsWithItsPermissions(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		for name, project := range map[string]string{"empty": "", "same": "#!/bin/sh\n"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				const rel, script = "run.sh", "#!/bin/sh\n"
				source := t.TempDir()
				path := filepath.Join(source, rel)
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
				mode := os.FileMode(0755)
				if kind == "live" {
					w.writeBytes(rel, []byte(script))
					testutil.FailErr(t, "worker mode", os.Chmod(filepath.Join(w.root, rel), mode))
					f.completeUnsealed(t, task)
				} else {
					w.view = requireMountedView(t, f.selector, w.root)
					f.completeWithChange(t, task, func() {
						w.writeBytes(rel, []byte(script))
						_, err := w.view.Core.SetAttr(w.path(rel), layeredfs.SetAttrRequest{Mode: &mode})
						testutil.FailErr(t, "worker mode", err)
					})
				}
				testutil.FailErr(t, "project", os.WriteFile(path, []byte(project), 0644))
				testutil.FailErr(t, "project mode", os.Chmod(path, 0644))
				in := api.PromoteOverlayInput{}
				if kind == "checkpoint" && project != script {
					in.Resolutions = []api.WorkerPromoteResolution{{Path: rel, Action: api.WorkerPromoteResolutionActionKeepTheirs}}
				}
				result, err := newMergeServiceForFixture(t, f).PromoteOverlay(t.Context(), "", task.ID, in)
				if err != nil || result.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("landing %v %v", result.Status, err)
				}
				assertFileHolds(t, path, script)
				info, err := os.Stat(path)
				if err != nil || info.Mode().Perm() != mode {
					t.Fatalf("file mode %v want %v: %v", info, mode, err)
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
				if v.conflict.Reason == api.WorkerPromoteReasonUnreadable || v.conflict.Reason == api.WorkerPromoteReasonArtifact {
					b.Fatal("did not compare text")
				}
			}
		})
	}
}

type inspectBeforeRollback struct {
	MergeStore
	inspect func()
	failure error
}

func (s inspectBeforeRollback) CommitPromotion(context.Context, string, string, PromotionCommit) error {
	s.inspect()
	return s.failure
}

func TestWorkerPermissionsAcrossLandingAndUndo(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			before := map[string]os.FileMode{"enable": 0644, "disable": 0755}
			after := map[string]os.FileMode{"script": 0755, "private": 0600, "enable": 0755, "disable": 0644}
			for name, mode := range before {
				path := filepath.Join(dir, name)
				testutil.FailErr(t, "seed file", os.WriteFile(path, []byte(name), mode))
				testutil.FailErr(t, "seed mode", os.Chmod(path, mode))
			}
			f := layeredWorkerAt(t, nil, dir, workspace.Filesystem{})
			if kind == "live" {
				f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
			}
			task := f.claim(t)
			edit := func() {
				for name, mode := range after {
					path := filepath.Join(task.WorkspaceRoot, name)
					if _, exists := before[name]; !exists {
						testutil.FailErr(t, "new file", os.WriteFile(path, []byte(name), mode))
					}
					testutil.FailErr(t, "worker mode", os.Chmod(path, mode))
				}
			}
			if kind == "live" {
				edit()
				f.completeUnsealed(t, task)
			} else {
				task = f.completeWithChange(t, task, edit)
			}
			_, _, published, err := session.OpenTaskCheckpointStore(t.Context(), task, "")
			if err != nil || published != (kind == "checkpoint") {
				t.Fatalf("published %v for %s, %v", published, kind, err)
			}
			check := func(expected map[string]os.FileMode) {
				t.Helper()
				for name := range after {
					path := filepath.Join(dir, name)
					info, err := os.Lstat(path)
					mode, exists := expected[name]
					if !exists {
						if !errors.Is(err, os.ErrNotExist) {
							t.Errorf("undo left %s: %v, %v", name, info, err)
						}
						continue
					}
					if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != mode {
						t.Errorf("%s: got %v, %v, want %v", name, info, err, mode)
					}
					assertFileHolds(t, path, name)
				}
			}
			svc := newMergeServiceForFixture(t, f)
			preview, err := svc.PreviewForSession(t.Context(), "", task.ID, "", nil)
			if err != nil || len(preview.CleanPaths) != len(after) || len(preview.Conflicts) != 0 {
				t.Fatalf("permission preview %+v, %v", preview, err)
			}
			failure := errors.New("cannot commit promotion")
			store := svc.Store
			svc.Store = inspectBeforeRollback{MergeStore: store, inspect: func() { check(after) }, failure: failure}
			if _, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{}); !errors.Is(err, failure) {
				t.Fatalf("commit failure returned %v", err)
			}
			check(before)
			svc.Store = store
			result, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
			if err != nil || result.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("landing after undo: %s, %v", result.Status, err)
			}
			check(after)
		})
	}
}
