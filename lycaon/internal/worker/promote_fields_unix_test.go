//go:build linux || darwin

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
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
					want = strings.Replace(worker, "middle", "*/ broken", 1)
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
				if err != nil || result.Status != api.WorkerMergeStatusMerged {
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

// workerVersion completes a worker that left one file with these bytes and permissions. An empty
// start means that the file was not there.
func workerVersion(t *testing.T, kind, rel, start, worker string, mode os.FileMode) (*MergeService, string, string) {
	t.Helper()
	source := t.TempDir()
	path := filepath.Join(source, rel)
	if start != "" {
		testutil.FailErr(t, "start", os.WriteFile(path, []byte(start), 0644))
		testutil.FailErr(t, "start mode", os.Chmod(path, 0644))
	}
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
		})
	}
	return newMergeServiceForFixture(t, f), task.ID, path
}

func assertLanded(t *testing.T, svc *MergeService, id, path, want string, mode os.FileMode, choices ...api.WorkerPromoteResolution) {
	t.Helper()
	result, err := svc.PromoteOverlay(t.Context(), "", id, api.PromoteOverlayInput{Resolutions: choices})
	if err != nil || result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("landing %v %v", result.Status, err)
	}
	assertFileHolds(t, path, want)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != mode {
		t.Fatalf("file mode %v want %v: %v", info, mode, err)
	}
}

// A start version without text leaves only whole versions to choose, and the choice is carried out.
func TestChoiceNeedsNoTextOfTheStart(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		for name, start := range map[string]string{"binary": "\x89PNG\x00\n", "large": strings.Repeat("x", promoteConflictMaxFileBytes+1)} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				svc, id, path := workerVersion(t, kind, "a.txt", start, "worker\n", 0750)
				testutil.FailErr(t, "project", os.WriteFile(path, []byte("project\n"), 0644))
				preview, err := svc.PreviewForSession(t.Context(), "", id, PromoteDetailHunks, nil)
				testutil.FailErr(t, "preview", err)
				if len(preview.Conflicts) != 1 || preview.Conflicts[0].Reason == api.WorkerPromoteReasonUnreadable {
					t.Fatalf("conflicts %+v, want one between readable versions", preview.Conflicts)
				}
				assertLanded(t, svc, id, path, "worker\n", 0750, api.WorkerPromoteResolution{Path: "a.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs})
			})
		}
	}
}

// A worker that changed only the permissions leaves the project's own content in place, also when its
// version is chosen.
func TestPermissionsLandOnTheProjectsContent(t *testing.T) {
	chosen := api.WorkerPromoteResolution{Path: "a.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs}
	for _, kind := range []string{"checkpoint", "live"} {
		for name, project := range map[string]string{"text": "project\n", "not text": "\x89PNG\x00\nproject", "large": strings.Repeat("project\n", checkpoint.MaxMergeBytes/8+1)} {
			for choice, choices := range map[string][]api.WorkerPromoteResolution{"no choice": nil, "worker chosen": {chosen}} {
				t.Run(kind+"/"+name+"/"+choice, func(t *testing.T) {
					svc, id, path := workerVersion(t, kind, "a.txt", "start\n", "start\n", 0750)
					testutil.FailErr(t, "project", os.WriteFile(path, []byte(project), 0644))
					assertLanded(t, svc, id, path, project, 0750, choices...)
				})
			}
		}
	}
}

// A conflict names the text and the permissions when both sides changed both.
func TestConflictNamesTextAndPermissions(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		t.Run(kind, func(t *testing.T) {
			svc, id, path := workerVersion(t, kind, "a.txt", "1\n2\n3\n", "1\nW\n3\n", 0750)
			testutil.FailErr(t, "project", os.WriteFile(path, []byte("1\nP\n3\n"), 0644))
			testutil.FailErr(t, "project mode", os.Chmod(path, 0600))
			preview, err := svc.PreviewForSession(t.Context(), "", id, PromoteDetailHunks, nil)
			testutil.FailErr(t, "preview", err)
			if len(preview.Conflicts) != 1 || len(preview.Conflicts[0].Hunks) != 1 || len(preview.Conflicts[0].Summary) != 2 {
				t.Fatalf("conflicts %+v, want the lines and both causes", preview.Conflicts)
			}
		})
	}
}

// A file that both sides added with different permissions lands neither of them unasked, and a choice
// gives the file those of the chosen side.
func TestDifferentPermissionsOfAnAddedFileAreAChoice(t *testing.T) {
	const rel, script = "run.sh", "#!/bin/sh\n"
	modes := map[api.WorkerPromoteResolutionAction]os.FileMode{
		api.WorkerPromoteResolutionActionKeepTheirs: 0755,
		api.WorkerPromoteResolutionActionKeepOurs:   0600,
	}
	for _, kind := range []string{"checkpoint", "live"} {
		for action, mode := range modes {
			t.Run(kind+"/"+string(action), func(t *testing.T) {
				svc, id, path := workerVersion(t, kind, rel, "", script, 0755)
				testutil.FailErr(t, "project", os.WriteFile(path, []byte(script), 0600))
				testutil.FailErr(t, "project mode", os.Chmod(path, 0600))
				preview, err := svc.PreviewForSession(t.Context(), "", id, PromoteDetailHunks, nil)
				testutil.FailErr(t, "preview", err)
				if len(preview.Conflicts) != 1 {
					t.Fatalf("conflicts %+v, want the permissions", preview.Conflicts)
				}
				want, err := conflictWhy{Cause: checkpoint.CauseAttributesOverlap}.text(t.Context())
				testutil.FailErr(t, "cause", err)
				if got := preview.Conflicts[0].Summary; !slices.Equal(got, []string{want}) {
					t.Errorf("causes %q, want %q", got, want)
				}
				assertLanded(t, svc, id, path, script, mode, api.WorkerPromoteResolution{Path: rel, Action: action})
			})
		}
	}
}

// Both paths say that each side added the file, and give the differing text with a place to settle it.
func TestDifferentAddedFilesShowWhatDiffers(t *testing.T) {
	const rel, project, added = "note.txt", "one\nproject\n", "one\nworker\n"
	for _, kind := range []string{"checkpoint", "live"} {
		t.Run(kind, func(t *testing.T) {
			svc, id, path := workerVersion(t, kind, rel, "", added, 0o644)
			testutil.FailErr(t, "project", os.WriteFile(path, []byte(project), 0o644))
			testutil.FailErr(t, "project mode", os.Chmod(path, 0o644))
			preview, err := svc.PreviewForSession(t.Context(), "", id, PromoteDetailHunks, nil)
			testutil.FailErr(t, "preview", err)
			if len(preview.Conflicts) != 1 || len(preview.Conflicts[0].Hunks) != 1 {
				t.Fatalf("conflicts %+v, want one with one place", preview.Conflicts)
			}
			want, err := conflictWhy{Cause: checkpoint.CauseBothAdded}.text(t.Context())
			testutil.FailErr(t, "cause", err)
			if got := preview.Conflicts[0].Summary; !slices.Contains(got, want) {
				t.Errorf("causes %q, want %q", got, want)
			}
			hunk := preview.Conflicts[0].Hunks[0]
			if hunk.Primary != project || hunk.Branch != added {
				t.Errorf("place shows %q and %q", hunk.Primary, hunk.Branch)
			}
			assertLanded(t, svc, id, path, "one\nboth\n", 0o644, api.WorkerPromoteResolution{
				Path: rel, Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks: []api.WorkerPromoteHunkResolution{{StartLine: hunk.StartLine, EndLine: hunk.EndLine, Content: "one\nboth\n"}},
			})
		})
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
			project := promotePrimarySnapshot{content: checkpoint.HeldContent(ours), exists: true}
			live := &liveLanding{project: project, worker: promotePrimarySnapshot{content: checkpoint.HeldContent(theirs), exists: true}}
			b.ReportAllocs()
			for b.Loop() {
				v := assessFileContent(b.Context(), "item", reader, project, live, live.worker.content, true)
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
