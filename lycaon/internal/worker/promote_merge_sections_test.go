package worker

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type mergeLandingFixture struct {
	svc        *MergeService
	taskID     string
	file       string
	workerFile string
}

func newMergeLandingFixture(t *testing.T, kind, rel, base, project, workerText string) mergeLandingFixture {
	t.Helper()
	source := t.TempDir()
	file := filepath.Join(source, rel)
	testutil.FailErr(t, "write base", os.WriteFile(file, []byte(base), 0o644))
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
		w.writeBytes(rel, []byte(workerText))
		f.completeUnsealed(t, task)
	} else {
		w.view = requireMountedView(t, f.selector, w.root)
		f.completeWithChange(t, task, func() {
			w.writeBytes(rel, []byte(workerText))
		})
	}
	testutil.FailErr(t, "write project", os.WriteFile(file, []byte(project), 0o644))
	return mergeLandingFixture{
		svc:        newMergeServiceForFixture(t, f),
		taskID:     task.ID,
		file:       file,
		workerFile: filepath.Join(task.WorkspaceRoot, rel),
	}
}

func TestOneTextMergeDecidesSavedAndLive(t *testing.T) {
	cases := []struct {
		name         string
		base         string
		project      string
		worker       string
		wantConflict bool
		wantLanded   string
	}{
		{
			name:       "CRLF",
			base:       "a\r\nb\r\nc\r\n",
			project:    "A\r\nb\r\nc\r\n",
			worker:     "a\r\nb\r\nC\r\n",
			wantLanded: "A\r\nb\r\nC\r\n",
		},
		{
			name:       "mixed endings",
			base:       "a\r\nb\nc\r\n",
			project:    "A\r\nb\nc\r\n",
			worker:     "a\r\nb\nC\r\n",
			wantLanded: "A\r\nb\nC\r\n",
		},
		{
			name:       "no last line ending",
			base:       "a\nb\nc",
			project:    "A\nb\nc",
			worker:     "a\nb\nC",
			wantLanded: "A\nb\nC",
		},
		{
			name:       "blank lines",
			base:       "a\n\nb\n\nc\n",
			project:    "A\n\nb\n\nc\n",
			worker:     "a\n\nb\n\nC\n",
			wantLanded: "A\n\nb\n\nC\n",
		},
		{
			name:       "insertion above an edit",
			base:       "a\nb\nc\nd\n",
			project:    "top\na\nb\nc\nd\n",
			worker:     "a\nb\nc\nD\n",
			wantLanded: "top\na\nb\nc\nD\n",
		},
		{
			name:         "equal neighbouring lines conflict both ways",
			base:         "a\nrep\nrep\nz\n",
			project:      "a\nrep\nz\n",
			worker:       "a\nX\nrep\nrep\nz\n",
			wantConflict: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, kind := range []string{"checkpoint", "live"} {
				t.Run(kind, func(t *testing.T) {
					fx := newMergeLandingFixture(t, kind, "note.txt", tc.base, tc.project, tc.worker)
					out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{})
					if tc.wantConflict {
						overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
						if len(out.Conflicts) != 1 {
							t.Fatalf("conflicts = %+v, want 1", out.Conflicts)
						}
						assertFileHolds(t, fx.file, tc.project)
						return
					}
					testutil.FailErr(t, "promote", err)
					if out.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("status = %q, want merged", out.Status)
					}
					assertFileHolds(t, fx.file, tc.wantLanded)
				})
			}
		})
	}
}

func TestSectionResolutionSavedAndLive(t *testing.T) {
	for _, kind := range []string{"checkpoint", "live"} {
		t.Run(kind, func(t *testing.T) {
			runSectionResolutionCoreCases(t, kind)
			runSectionResolutionDriftAndEdgeCases(t, kind)
		})
	}
}

func runSectionResolutionCoreCases(t *testing.T, kind string) {
	t.Helper()
	t.Run("conflict in line 2 of long file", func(t *testing.T) {
		var lines []string
		for i := 1; i <= 40; i++ {
			lines = append(lines, fmt.Sprintf("line %d\n", i))
		}
		base := strings.Join(lines, "")
		pLines := append([]string(nil), lines...)
		wLines := append([]string(nil), lines...)
		pLines[1] = "project 2\n"
		wLines[1] = "worker 2\n"
		fx := newMergeLandingFixture(t, kind, "long.txt", base, strings.Join(pLines, ""), strings.Join(wLines, ""))

		preview, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)
		if len(preview.Conflicts) != 1 || len(preview.Conflicts[0].Hunks) != 1 {
			t.Fatalf("conflicts = %+v", preview.Conflicts)
		}
		h := preview.Conflicts[0].Hunks[0]
		if h.StartLine != 2 || h.EndLine != 2 {
			t.Fatalf("hunk = %+v, want line 2..2", h)
		}

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "long.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "chosen 2"}},
			}},
		})
		testutil.FailErr(t, "promote", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		wantLines := append([]string(nil), lines...)
		wantLines[1] = "chosen 2\n"
		assertFileHolds(t, fx.file, strings.Join(wantLines, ""))
	})

	t.Run("two conflicts one settled stays open", func(t *testing.T) {
		base := "1\n2\n3\n4\n5\n"
		project := "1\nP2\n3\nP4\n5\n"
		workerText := "1\nW2\n3\nW4\n5\n"
		fx := newMergeLandingFixture(t, kind, "two.txt", base, project, workerText)

		preview, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)
		if len(preview.Conflicts) != 1 || len(preview.Conflicts[0].Hunks) != 2 {
			t.Fatalf("conflicts = %+v", preview.Conflicts)
		}

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "two.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R2"}},
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict shown again, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
	})

	t.Run("conflict plus clean worker edit far away", func(t *testing.T) {
		base := "1\n2\n3\n4\n5\n6\n"
		project := "1\nP2\n3\n4\n5\n6\n"
		workerText := "1\nW2\n3\n4\n5\nW6\n"
		fx := newMergeLandingFixture(t, kind, "far.txt", base, project, workerText)

		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "far.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R2"}},
			}},
		})
		testutil.FailErr(t, "promote", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		assertFileHolds(t, fx.file, "1\nR2\n3\n4\n5\nW6\n")
	})

	t.Run("insertion without project lines", func(t *testing.T) {
		base := "a\nb\nc\n"
		project := "a\nc\n"
		workerText := "a\nB\nc\n"
		fx := newMergeLandingFixture(t, kind, "del.txt", base, project, workerText)

		preview, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)
		if len(preview.Conflicts) != 1 {
			t.Fatalf("conflicts = %+v", preview.Conflicts)
		}
		c := preview.Conflicts[0]
		if len(c.Hunks) != 0 {
			t.Fatalf("expected no sections when project has no lines, got %+v", c.Hunks)
		}
		if c.Primary != project || c.Branch != workerText {
			t.Fatalf("both sides must stay visible: primary=%q branch=%q", c.Primary, c.Branch)
		}

		// Can still be settled as a whole file.
		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:    "del.txt",
				Action:  api.WorkerPromoteResolutionActionKeepBoth,
				Content: "a\nB\nc\n",
			}},
		})
		testutil.FailErr(t, "promote whole file", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		assertFileHolds(t, fx.file, "a\nB\nc\n")
	})
}

func runSectionResolutionDriftAndEdgeCases(t *testing.T, kind string) {
	t.Helper()
	t.Run("CRLF and no last line ending", func(t *testing.T) {
		base := "a\r\nb\r\nc"
		project := "a\r\nP\r\nc"
		workerText := "a\r\nW\r\nc"
		fx := newMergeLandingFixture(t, kind, "crlf.txt", base, project, workerText)

		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "crlf.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R"}},
			}},
		})
		testutil.FailErr(t, "promote", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		assertFileHolds(t, fx.file, "a\r\nR\r\nc")
	})

	t.Run("project edited above between showing and choosing", func(t *testing.T) {
		base := "a\nb\nc\n"
		project := "a\nP\nc\n"
		workerText := "a\nW\nc\n"
		fx := newMergeLandingFixture(t, kind, "drift.txt", base, project, workerText)

		preview, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)
		if len(preview.Conflicts) != 1 || len(preview.Conflicts[0].Hunks) != 1 || preview.Conflicts[0].Hunks[0].StartLine != 2 {
			t.Fatalf("initial preview = %+v", preview.Conflicts)
		}

		editedProject := "inserted\na\nP\nc\n"
		testutil.FailErr(t, "edit project above", os.WriteFile(fx.file, []byte(editedProject), 0o644))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "drift.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R"}},
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 || len(out.Conflicts[0].Hunks) != 1 || out.Conflicts[0].Hunks[0].StartLine != 3 {
			t.Fatalf("expected conflict shown anew at line 3, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, editedProject)
	})

	t.Run("nothing stored after restart", func(t *testing.T) {
		base := "a\nb\nc\n"
		project := "a\nP\nc\n"
		workerText := "a\nW\nc\n"
		fx := newMergeLandingFixture(t, kind, "restart.txt", base, project, workerText)

		// No preview called (simulating restart with empty in-memory review store).
		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "restart.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R"}},
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 || len(out.Conflicts[0].Hunks) != 1 || out.Conflicts[0].Hunks[0].StartLine != 2 {
			t.Fatalf("expected conflict shown anew, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)

		// Now that the conflict was shown anew, the section choice succeeds.
		out2, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "restart.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R"}},
			}},
		})
		testutil.FailErr(t, "promote after fresh show", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out2.Status)
		}
		assertFileHolds(t, fx.file, "a\nR\nc\n")
	})

	t.Run("range over a clean worker edit", func(t *testing.T) {
		base := "1\n2\n3\n4\n5\n"
		project := "1\nP2\n3\n4\n5\n"
		workerText := "1\nW2\n3\nW4\n5\n"
		fx := newMergeLandingFixture(t, kind, "cover.txt", base, project, workerText)

		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "cover.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks: []api.WorkerPromoteHunkResolution{
					{StartLine: 2, EndLine: 2, Content: "R2"},
					{StartLine: 4, EndLine: 4, Content: "R4"},
				},
			}},
		})
		testutil.FailErr(t, "promote", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		assertFileHolds(t, fx.file, "1\nR2\n3\nR4\n5\n")
	})
}

func TestLiveReviewReopensWhenWorkerFileChangesBetweenReviewAndChoice(t *testing.T) {
	t.Run("hunk_choice", func(t *testing.T) {
		base := "1\n2\n3\n4\n5\n"
		project := "1\nP2\n3\n4\n5\n"
		workerText := "1\nW2\n3\n4\n5\n"
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)

		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)

		// Worker file changes after review to include an unreviewed edit on line 5.
		testutil.FailErr(t, "edit worker after review", os.WriteFile(fx.workerFile, []byte("1\nW2\n3\n4\nUNREVIEWED\n"), 0o644))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R2"}},
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict to reopen, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
	})

	t.Run("keep_theirs_choice", func(t *testing.T) {
		base := "1\n2\n3\n"
		project := "1\nP2\n3\n"
		workerText := "1\nW2\n3\n"
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)

		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		// Worker file changes after review before keep_theirs is submitted.
		testutil.FailErr(t, "edit worker after review", os.WriteFile(fx.workerFile, []byte("1\nUNREVIEWED\n3\n"), 0o644))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict to reopen on keep_theirs, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
	})

	t.Run("keep_theirs_without_prior_review_still_lands", func(t *testing.T) {
		base := "1\n2\n3\n"
		project := "1\nP2\n3\n"
		workerText := "1\nW2\n3\n"
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		testutil.FailErr(t, "promote without prior review", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q", out.Status)
		}
		assertFileHolds(t, fx.file, workerText)
	})
}

func TestLiveDeletionAgainstEncodingChangeConflictsThroughService(t *testing.T) {
	const utf8BOM = "\xef\xbb\xbf"
	base := "hello\n"
	bomBody := utf8BOM + base

	newLiveFixture := func(t *testing.T, rel string, workerOp func(workerFile string), projectOp func(projectFile string)) mergeLandingFixture {
		t.Helper()
		source := t.TempDir()
		file := filepath.Join(source, rel)
		testutil.FailErr(t, "write base", os.WriteFile(file, []byte(base), 0o644))
		testutil.FailErr(t, "chmod base", os.Chmod(file, 0o644))
		f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
		f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
		task := f.claim(t)
		workerFile := filepath.Join(task.WorkspaceRoot, rel)
		workerOp(workerFile)
		f.completeUnsealed(t, task)
		projectOp(file)
		return mergeLandingFixture{
			svc:        newMergeServiceForFixture(t, f),
			taskID:     task.ID,
			file:       file,
			workerFile: workerFile,
		}
	}

	t.Run("worker_deletes_project_adds_bom", func(t *testing.T) {
		fx := newLiveFixture(t, "a.txt",
			func(wf string) { testutil.FailErr(t, "delete worker file", os.Remove(wf)) },
			func(pf string) {
				testutil.FailErr(t, "write project bom", os.WriteFile(pf, []byte(bomBody), 0o644))
				testutil.FailErr(t, "chmod project", os.Chmod(pf, 0o644))
			},
		)
		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, bomBody)
	})

	t.Run("project_deletes_worker_adds_bom", func(t *testing.T) {
		fx := newLiveFixture(t, "a.txt",
			func(wf string) {
				testutil.FailErr(t, "write worker bom", os.WriteFile(wf, []byte(bomBody), 0o644))
				testutil.FailErr(t, "chmod worker", os.Chmod(wf, 0o644))
			},
			func(pf string) { testutil.FailErr(t, "delete project file", os.Remove(pf)) },
		)
		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected 1 conflict, got %+v", out.Conflicts)
		}
		if _, statErr := os.Stat(fx.file); !os.IsNotExist(statErr) {
			t.Fatalf("project file should remain absent, stat err = %v", statErr)
		}
	})

	t.Run("unchanged_control_worker_deletes", func(t *testing.T) {
		fx := newLiveFixture(t, "a.txt",
			func(wf string) { testutil.FailErr(t, "delete worker file", os.Remove(wf)) },
			func(string) {},
		)
		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote unchanged deletion", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q, want merged", out.Status)
		}
		if _, statErr := os.Stat(fx.file); !os.IsNotExist(statErr) {
			t.Fatalf("expected project file deleted, stat err = %v", statErr)
		}
	})
}

func TestLiveReviewReopensOnPermissionOnlyDriftThroughService(t *testing.T) {
	base := "1\n2\n3\n"
	project := "1\nP2\n3\n"
	workerText := "1\nW2\n3\n"

	t.Run("worker_chmod_before_keep_theirs", func(t *testing.T) {
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)
		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		testutil.FailErr(t, "chmod worker", os.Chmod(fx.workerFile, 0o755))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict to reopen, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
		info, err := os.Stat(fx.file)
		testutil.FailErr(t, "stat project", err)
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("project mode = %o, want 0644", info.Mode().Perm())
		}
	})

	t.Run("worker_chmod_before_hunk", func(t *testing.T) {
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)
		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailHunks, nil)
		testutil.FailErr(t, "preview", err)

		testutil.FailErr(t, "chmod worker", os.Chmod(fx.workerFile, 0o755))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepBoth,
				Hunks:  []api.WorkerPromoteHunkResolution{{StartLine: 2, EndLine: 2, Content: "R2"}},
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict to reopen, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
	})

	t.Run("project_chmod_before_keep_theirs", func(t *testing.T) {
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)
		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		testutil.FailErr(t, "chmod project", os.Chmod(fx.file, 0o755))

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) != 1 {
			t.Fatalf("expected conflict to reopen, got %+v", out.Conflicts)
		}
		assertFileHolds(t, fx.file, project)
		info, err := os.Stat(fx.file)
		testutil.FailErr(t, "stat project", err)
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("project mode = %o, want 0755", info.Mode().Perm())
		}
	})

	t.Run("unchanged_control_keep_theirs_lands", func(t *testing.T) {
		fx := newMergeLandingFixture(t, "live", "a.txt", base, project, workerText)
		_, err := fx.svc.PreviewForSession(t.Context(), "", fx.taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		out, err := fx.svc.PromoteOverlay(t.Context(), "", fx.taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		testutil.FailErr(t, "promote unchanged keep_theirs", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q, want merged", out.Status)
		}
		assertFileHolds(t, fx.file, workerText)
	})
}

func TestLiveReviewReopensOnWholeFileAndCleanPathDriftThroughService(t *testing.T) {
	newTwoFileLiveFixture := func(t *testing.T) (svc *MergeService, taskID, conflictFile, cleanFile string) {
		t.Helper()
		source := t.TempDir()
		conflictFile = filepath.Join(source, "a.txt")
		cleanFile = filepath.Join(source, "clean.txt")
		testutil.FailErr(t, "write base a.txt", os.WriteFile(conflictFile, []byte("1\n2\n3\n"), 0o644))
		testutil.FailErr(t, "write base clean.txt", os.WriteFile(cleanFile, []byte("line1\nline2\nline3\n"), 0o644))
		f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
		f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
		task := f.claim(t)
		testutil.FailErr(t, "worker a.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "a.txt"), []byte("1\nW2\n3\n"), 0o644))
		testutil.FailErr(t, "worker clean.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "clean.txt"), []byte("W1\nline2\nline3\n"), 0o644))
		f.completeUnsealed(t, task)
		testutil.FailErr(t, "project a.txt", os.WriteFile(conflictFile, []byte("1\nP2\n3\n"), 0o644))
		return newMergeServiceForFixture(t, f), task.ID, conflictFile, cleanFile
	}

	t.Run("whole_file_keep_both_reopens_after_concurrent_project_save", func(t *testing.T) {
		svc, taskID, conflictFile, cleanFile := newTwoFileLiveFixture(t)
		_, err := svc.PreviewForSession(t.Context(), "", taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		testutil.FailErr(t, "concurrent project save on a.txt", os.WriteFile(conflictFile, []byte("1\nCONCURRENT\n3\n"), 0o644))

		out, err := svc.PromoteOverlay(t.Context(), "", taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:    "a.txt",
				Action:  api.WorkerPromoteResolutionActionKeepBoth,
				Content: "1\nMERGED\n3\n",
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) == 0 {
			t.Fatalf("expected conflict to reopen, got %+v", out)
		}
		assertFileHolds(t, conflictFile, "1\nCONCURRENT\n3\n")
		assertFileHolds(t, cleanFile, "line1\nline2\nline3\n")
	})

	t.Run("clean_path_beside_conflict_reopens_after_concurrent_project_save", func(t *testing.T) {
		svc, taskID, conflictFile, cleanFile := newTwoFileLiveFixture(t)
		_, err := svc.PreviewForSession(t.Context(), "", taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		// Non-overlapping edit on clean.txt: three-way merge would still be clean if review were not checked.
		testutil.FailErr(t, "concurrent project save on clean.txt", os.WriteFile(cleanFile, []byte("line1\nline2\nP3\n"), 0o644))

		out, err := svc.PromoteOverlay(t.Context(), "", taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:   "a.txt",
				Action: api.WorkerPromoteResolutionActionKeepTheirs,
			}},
		})
		overlayRequireRejectCode(t, err, policycode.OverlayPromoteConflict.String())
		if len(out.Conflicts) == 0 {
			t.Fatalf("expected conflict to reopen, got %+v", out)
		}
		assertFileHolds(t, conflictFile, "1\nP2\n3\n")
		assertFileHolds(t, cleanFile, "line1\nline2\nP3\n")
	})

	t.Run("unchanged_control_lands_whole_file_keep_both_and_clean_path", func(t *testing.T) {
		svc, taskID, conflictFile, cleanFile := newTwoFileLiveFixture(t)
		_, err := svc.PreviewForSession(t.Context(), "", taskID, PromoteDetailFull, nil)
		testutil.FailErr(t, "preview", err)

		out, err := svc.PromoteOverlay(t.Context(), "", taskID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{
				Path:    "a.txt",
				Action:  api.WorkerPromoteResolutionActionKeepBoth,
				Content: "1\nMERGED\n3\n",
			}},
		})
		testutil.FailErr(t, "promote unchanged whole_file keep_both", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("status = %q, want merged", out.Status)
		}
		assertFileHolds(t, conflictFile, "1\nMERGED\n3\n")
		assertFileHolds(t, cleanFile, "W1\nline2\nline3\n")
	})
}

func TestLiveStaleCleanPathReturnsStaleReviewWithoutZeroConflictReject(t *testing.T) {
	source := t.TempDir()
	cleanFile := filepath.Join(source, "clean.txt")
	testutil.FailErr(t, "write base clean.txt", os.WriteFile(cleanFile, []byte("line1\nline2\nline3\n"), 0o644))
	f := layeredWorkerAt(t, nil, source, workspace.Filesystem{})
	f.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{f.manager})
	task := f.claim(t)
	testutil.FailErr(t, "worker clean.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "clean.txt"), []byte("W1\nline2\nline3\n"), 0o644))
	f.completeUnsealed(t, task)
	svc := newMergeServiceForFixture(t, f)

	_, err := svc.PreviewForSession(t.Context(), "", task.ID, PromoteDetailFull, nil)
	testutil.FailErr(t, "preview", err)

	// Non-overlapping concurrent project save: fresh assessment has 0 conflicts.
	testutil.FailErr(t, "concurrent project save", os.WriteFile(cleanFile, []byte("line1\nline2\nP3\n"), 0o644))

	out, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
		t.Fatalf("PromoteOverlay err = %v, want ErrStalePreviewTargetChanged (not zero-conflict OVERLAY_PROMOTE_CONFLICT)", err)
	}
	if len(out.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts in fresh review, got %+v", out.Conflicts)
	}
	if !slices.Contains(out.CleanPaths, "clean.txt") {
		t.Fatalf("expected fresh review to include clean.txt, got CleanPaths=%v", out.CleanPaths)
	}
	// No write occurred on stale review.
	assertFileHolds(t, cleanFile, "line1\nline2\nP3\n")

	// After the refreshed review, promoting again lands cleanly.
	out2, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote after refreshed review", err)
	if out2.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q, want merged", out2.Status)
	}
	assertFileHolds(t, cleanFile, "W1\nline2\nP3\n")
}

// A replacement of a project file too large to hold keeps the encoding that the file starts with.
func TestReplacingALargeFileKeepsItsEncoding(t *testing.T) {
	folder := t.TempDir()
	for _, encoding := range []string{textfile.UTF8, textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		encode := func(text string) []byte {
			raw, err := textfile.EncodeBounded(text, encoding, textfile.LimitsForRaw(8*checkpoint.MaxMergeBytes))
			testutil.FailErr(t, "encode", err)
			return raw
		}
		body := encode(strings.Repeat("größe\n", checkpoint.MaxMergeBytes/4))
		testutil.FailErr(t, "seed "+encoding, os.WriteFile(filepath.Join(folder, encoding), body, 0o600))
		project, _, err := checkpoint.ReadContent(bytes.NewReader(body), int64(len(body)), checkpoint.FileContent(folder, encoding))
		testutil.FailErr(t, "read project", err)
		if !project.Large {
			t.Fatalf("%s: %d bytes are held", encoding, len(project.Body))
		}
		for _, text := range []string{"größe\n", strings.Repeat("größe\n", promoteConflictMaxFileBytes/4)} {
			got, err := resolvedPrimaryBytes(project, true, encoding, api.WorkerPromoteResolution{Content: text})
			testutil.FailErr(t, "replace "+encoding, err)
			if !bytes.Equal(got, encode(text)) {
				t.Errorf("%s: the replacement of %d bytes holds %d others", encoding, len(encode(text)), len(got))
			}
		}
	}
}
