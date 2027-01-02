package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteTransactionRecoversShippedJournal(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	task := &api.WorkerTask{ID: "job-shipped", WorkspacePath: root, WorkerFolders: api.WorkerFolders{WorkspaceRoot: filepath.Join(root, "branch")}}
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(task.WorkspaceRoot, 0o755))
	primary := filepath.Join(root, "a.txt")
	testutil.FailErr(t, "seed landed target", os.WriteFile(primary, []byte("new\n"), 0o644))
	testutil.FailErr(t, "chmod landed target", os.Chmod(primary, 0o644))
	txPath := shippedPromoteJournalPath(dataDir, task.ID)
	testutil.FailErr(t, "mkdir journals", os.MkdirAll(filepath.Dir(txPath), 0o700))
	// The exact bytes the released build writes for one edited file.
	shipped := fmt.Sprintf(`{"version":1,"job_id":"job-shipped","mutations":[{"path":"a.txt","original":"b2xkCg==","original_exists":true,"original_mode":420,"target_sha256":%q,"target_exists":true,"target_mode":420}]}`, contentSHA256([]byte("new\n")))
	testutil.FailErr(t, "write shipped journal", os.WriteFile(txPath, []byte(shipped), 0o600))

	promote := PromoteRootsForTask(task, nil)
	found, err := recoverPromoteTransaction(t.Context(), dataDir, task.ID, promote, task)
	testutil.FailErr(t, "recover shipped journal", err)
	if !found {
		t.Fatal("shipped journal not found")
	}
	raw, err := os.ReadFile(primary)
	testutil.FailErr(t, "read recovered", err)
	if string(raw) != "old\n" {
		t.Fatalf("recovered = %q", raw)
	}

	for name, body := range map[string]string{
		"unknown version":    `{"version":3,"job_id":"job-shipped","mutations":[]}`,
		"unreleased version": `{"version":2,"job_id":"job-shipped","phase":"applying","mutations":[]}`,
		"shipped with phase": `{"version":1,"job_id":"job-shipped","phase":"applying","mutations":[]}`,
		"unknown field":      `{"version":1,"job_id":"job-shipped","unknown":true,"mutations":[]}`,
		"foreign job":        `{"version":1,"job_id":"other","mutations":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			testutil.FailErr(t, "write journal", os.WriteFile(txPath, []byte(body), 0o600))
			if _, err := recoverPromoteTransaction(t.Context(), dataDir, task.ID, promote, task); err == nil {
				t.Fatal("unwritten journal shape accepted")
			}
			if raw, err := os.ReadFile(primary); err != nil || string(raw) != "old\n" {
				t.Fatalf("refusal mutated primary: %q %v", raw, err)
			}
		})
	}
}

func TestPromoteTransactionWithoutHardLinkSupport(t *testing.T) {
	unavailable := func(fseffect.HardLinkRequest) error { return &os.LinkError{Op: "link", Err: syscall.EXDEV} }
	seed := func(t *testing.T) (*api.WorkerTask, string, []promoteMutation) {
		root := t.TempDir()
		task := &api.WorkerTask{ID: "job-volume", WorkspacePath: root, WorkerFolders: api.WorkerFolders{WorkspaceRoot: filepath.Join(root, "branch")}}
		testutil.FailErr(t, "mkdir branch", os.MkdirAll(task.WorkspaceRoot, 0o755))
		primary := filepath.Join(root, "a.txt")
		testutil.FailErr(t, "seed primary", os.WriteFile(primary, []byte("old\n"), 0o640))
		testutil.FailErr(t, "chmod primary", os.Chmod(primary, 0o640))
		return task, primary, []promoteMutation{{path: "a.txt", original: checkpoint.HeldContent([]byte("old\n")), originalExists: true, originalMode: 0o640, target: checkpoint.HeldContent([]byte("new\n")), targetExists: true}}
	}
	settle := func(t *testing.T, dataDir string, task *api.WorkerTask, primary string, effects checkpoint.TransactionConfig, plans []promoteMutation) {
		t.Helper()
		effects.Reached = func(step checkpoint.TransactionStep, _ string) error {
			if step == checkpoint.StepTargetMutated {
				panic(errPromoteCrash)
			}
			return nil
		}
		promote := PromoteRootsForTask(task, nil)
		tx, err := beginPromoteTransactionWith(dataDir, task.ID, plans, effects)
		testutil.FailErr(t, "begin", err)
		crashDuring(t, func() { _ = tx.apply(t.Context(), promote, task) })
		if entries, err := os.ReadDir(filepath.Join(promoteTransactionDir(dataDir, task.ID), "retained")); err == nil && len(entries) != 0 {
			t.Fatalf("retained an inode without link support: %v", entries)
		}
		if raw, err := os.ReadFile(primary); err != nil || string(raw) != "new\n" {
			t.Fatalf("mutation did not land: %q %v", raw, err)
		}
		found, err := recoverPromoteTransaction(t.Context(), dataDir, task.ID, promote, task)
		testutil.FailErr(t, "recover", err)
		if !found {
			t.Fatal("journal not found")
		}
		info, err := os.Stat(primary)
		testutil.FailErr(t, "stat recovered", err)
		if raw, err := os.ReadFile(primary); err != nil || string(raw) != "old\n" || info.Mode().Perm() != 0o640 {
			t.Fatalf("recovered = %q mode %o err %v", raw, info.Mode().Perm(), err)
		}
	}

	t.Run("single name restores from journal content", func(t *testing.T) {
		dataDir := t.TempDir()
		task, primary, plans := seed(t)
		settle(t, dataDir, task, primary, checkpoint.TransactionConfig{RetainLink: unavailable}, plans)
	})
	t.Run("distinct filesystem", func(t *testing.T) {
		dataDir, err := os.MkdirTemp("/dev/shm", "promote-transaction-") //nolint:usetesting // The data must sit on a second filesystem.
		if err != nil {
			t.Skip("no second filesystem available")
		}
		t.Cleanup(func() { _ = os.RemoveAll(dataDir) })
		task, primary, plans := seed(t)
		if same, err := fspath.SameFilesystem(dataDir, primary); err != nil || same {
			t.Skip("no second filesystem available")
		}
		settle(t, dataDir, task, primary, checkpoint.TransactionConfig{}, plans)
	})
	t.Run("aliased original refuses before mutation", func(t *testing.T) {
		dataDir := t.TempDir()
		task, primary, plans := seed(t)
		testutil.FailErr(t, "link alias", os.Link(primary, filepath.Join(t.TempDir(), "alias")))
		tx, err := beginPromoteTransactionWith(dataDir, task.ID, plans, checkpoint.TransactionConfig{RetainLink: unavailable})
		testutil.FailErr(t, "begin", err)
		if err := tx.apply(t.Context(), PromoteRootsForTask(task, nil), task); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("apply = %v, want cross-device refusal", err)
		}
		if raw, err := os.ReadFile(primary); err != nil || string(raw) != "old\n" {
			t.Fatalf("refusal mutated primary: %q %v", raw, err)
		}
	})
	t.Run("other link failures are not a capability", func(t *testing.T) {
		dataDir := t.TempDir()
		task, primary, plans := seed(t)
		tx, err := beginPromoteTransactionWith(dataDir, task.ID, plans, checkpoint.TransactionConfig{RetainLink: func(fseffect.HardLinkRequest) error { return syscall.EIO }})
		testutil.FailErr(t, "begin", err)
		if err := tx.apply(t.Context(), PromoteRootsForTask(task, nil), task); !errors.Is(err, syscall.EIO) {
			t.Fatalf("apply = %v, want EIO", err)
		}
		if raw, err := os.ReadFile(primary); err != nil || string(raw) != "old\n" {
			t.Fatalf("failure mutated primary: %q %v", raw, err)
		}
	})
}

func TestReleasedResultPromotion(t *testing.T) {
	setupReleased := func(t *testing.T, store *db.Store) (*workerrecords.Store, SQLServices, *workspacebaseline.Store, *MergeService) {
		t.Helper()
		state := testbaseline.DataDir(t, store)
		records := workerrecords.New(store)
		session.SetRoundCheckpoints(records.RoundByJob)
		t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
		mgr := promotionWorkspace(t, enginepaths.WorkerBranchesRootUnder(state))
		t.Cleanup(mgr.CloseRecovery)
		services := NewSQLServices(store, 1)
		branches := services.Queue.Branches
		baselines := sourceledger.New(store, filepath.Join(state, "source-content"), sourceledger.Timing{}).Baselines
		t.Cleanup(func() { testutil.FailErr(t, "close baseline store", baselines.Close()) })
		branches.SetBaselineStore(baselines)
		branches.SetWorkerWorkspaceManager(earlierFormatBranches{mgr})
		svc := &MergeService{Queue: services.Tasks, Sessions: services.Tasks, Names: records, Branches: branches, Store: services.Promotions, Workspace: mgr, DataDir: state}
		return records, services, baselines, svc
	}

	for _, job := range []string{"waiting", "captured"} {
		t.Run(job, func(t *testing.T) {
			testdbfixture.ReleasedWorkers(t, func(t *testing.T, store *db.Store, projectID string) {
				ctx := t.Context()
				records, services, baselines, svc := setupReleased(t, store)
				project := t.TempDir()
				task, found, err := services.Tasks.ReadTask(ctx, job)
				testutil.FailErr(t, "load result", err)
				if !found || task.ProjectID != projectID {
					t.Fatalf("job %s = %+v", job, task)
				}
				root := task.WorkspaceRoot
				testutil.FailErr(t, "create branch", os.MkdirAll(root, 0o700))
				testbaseline.RecordBranch(t, "root", project, root)
				baseline := testbaseline.Durable(t, "root", store, job, project)
				baseID, err := workspacebaseline.ID(baseline)
				testutil.FailErr(t, "baseline identity", err)
				name := filepath.Join(root, "answer.txt")
				testutil.FailErr(t, "write worker result", os.WriteFile(name, []byte(job), 0o600))
				var overlayPath string
				var capture any
				if job == "captured" {
					roots := []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}
					overlay, err := baselines.CaptureOverlay(ctx, job, baseline, roots, root)
					testutil.FailErr(t, "capture result", err)
					overlayPath = overlay.Path
					capture, err = workspacebaseline.ID(overlayPath)
					testutil.FailErr(t, "capture identity", err)
					testutil.FailErr(t, "later folder contents", os.WriteFile(name, []byte("other worker"), 0o600))
				}
				_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET workspace_path = ?, workspace_baseline_id = ?, workspace_overlay_id = ? WHERE id = ?`, project, baseID, capture, job)
				testutil.FailErr(t, "attach result fixtures", err)
				svc.Scans = overlayStaticScanHook{planID: "land-" + job}
				reviews := workerops.Service{Reader: workerops.Reader{Records: records, Jobs: services.Tasks}}
				review := func() error {
					actor := workerrecords.Actor{Role: workerrecords.RoleCoordinator, SessionID: "coord", PrincipalID: "coord"}
					handle := "result-" + job
					_, err := reviews.Review(ctx, actor, handle)
					return reviewReject(handle, err)
				}
				wantReject(t, review(), policycode.ReviewSourceUnavailable.String())
				preview, err := svc.PreviewForSession(ctx, "coord", job, "", nil)
				testutil.FailErr(t, "open pending changes", err)
				if len(preview.Paths) != 1 || preview.Paths[0] != "answer.txt" {
					t.Fatalf("preview %+v", preview)
				}
				var wantUnread []string
				for _, id := range []string{"captured", "shared", "waiting"} {
					if id == job {
						continue
					}
					names, ok, err := records.NamesByJob(ctx, id)
					if err != nil || !ok || names.Worker == "" {
						t.Fatalf("missing worker for %s: %+v %v", id, names, err)
					}
					wantUnread = append(wantUnread, names.Worker)
				}
				slices.Sort(wantUnread)
				checkUnread := func(out api.WorkerMergeResult) {
					t.Helper()
					gap := out.UnknownOverlap
					if gap == nil || gap.ListUnread || gap.UnnamedCount != 0 || gap.WorkersOmitted != 0 || !slices.Equal(gap.Workers, wantUnread) || len(out.OverlapOverlayIDs) != 0 {
						t.Fatalf("unread %+v want %v, overlaps %v", gap, wantUnread, out.OverlapOverlayIDs)
					}
				}
				checkUnread(preview)
				if job == "waiting" {
					checkInterruptedComparison(t, svc, job, root, project)
				}
				out, err := svc.PromoteOverlay(ctx, "coord", job, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote", err)
				checkUnread(out)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promotion %+v", out)
				}
				body, err := os.ReadFile(filepath.Join(project, "answer.txt"))
				testutil.FailErr(t, "read saved answer", err)
				if string(body) != job {
					t.Fatalf("saved %q, want %q", body, job)
				}
				if job == "waiting" {
					late, err := os.ReadFile(filepath.Join(project, "second.txt"))
					testutil.FailErr(t, "read later addition", err)
					if string(late) != "second" {
						t.Fatalf("later addition = %q", late)
					}
				}
				if job == "captured" {
					checkSavedCaptureRetention(t, store, baselines, project, baseline, overlayPath)
					remaining, err := os.ReadFile(name)
					testutil.FailErr(t, "read later work", err)
					if string(remaining) != "other worker" {
						t.Fatalf("later work replaced by %q", remaining)
					}
				}
				wantReject(t, review(), policycode.ReviewOfNotAdmitted.String())
				round, ok, err := records.RoundByJob(ctx, job)
				testutil.FailErr(t, "read saved evidence", err)
				if changed := round.Changed(); !ok || changed == nil || !*changed {
					t.Fatalf("saved history = %+v", round)
				}
			})
		})
	}
	t.Run("shared", func(t *testing.T) {
		testdbfixture.ReleasedWorkers(t, func(t *testing.T, store *db.Store, _ string) {
			ctx := t.Context()
			_, services, _, svc := setupReleased(t, store)
			shared, ok := services.Tasks.Get("shared")
			if !ok || shared.MergeStatus != api.WorkerMergeStatusPending {
				t.Fatalf("shared result lost: %+v", shared)
			}
			testutil.FailErr(t, "create shared branch", os.MkdirAll(shared.WorkspaceRoot, 0o700))
			testutil.FailErr(t, "seed shared folder contents", os.WriteFile(filepath.Join(shared.WorkspaceRoot, "answer.txt"), []byte("other worker"), 0o600))
			_, err := svc.RejectOverlay(ctx, "coord", shared.ID, "discard unresolved result")
			testutil.FailErr(t, "reject shared result", err)
			rejected, ok := services.Tasks.Get(shared.ID)
			if !ok || rejected.MergeStatus != api.WorkerMergeStatusRejected || rejected.ResultDisposition != api.WorkerResultDisposition(workerrecords.ChangeRejected) {
				t.Fatalf("shared result after rejection: %+v", rejected)
			}
			body, err := os.ReadFile(filepath.Join(shared.WorkspaceRoot, "answer.txt"))
			testutil.FailErr(t, "read separate edits after rejection", err)
			if string(body) != "other worker" {
				t.Fatalf("shared folder after rejection = %q", body)
			}
		})
	})
}

type disconnectedResult struct{ withdrawRecord }

func (r *disconnectedResult) RecordPromotedPrimaryPaths(ctx context.Context, id string, paths []tools.PrimaryMutation) {
	r.err = os.WriteFile(filepath.Join(r.path, "second.txt"), []byte("second"), 0o600)
	if r.err == nil {
		r.withdrawRecord.RecordPromotedPrimaryPaths(ctx, id, paths)
	}
}

func checkInterruptedComparison(t *testing.T, svc *MergeService, job, root, project string) {
	t.Helper()
	r := &disconnectedResult{withdrawRecord{path: root}}
	svc.Captures = r
	out, err := svc.PromoteOverlay(t.Context(), "coord", job, api.PromoteOverlayInput{})
	svc.Captures = nil
	testutil.FailErr(t, "disconnect after the first file was planned", r.err)
	if !r.done || err == nil || out.Status == api.WorkerMergeStatusMerged {
		t.Fatalf("lost result during promotion: disconnected=%v status=%s err=%v", r.done, out.Status, err)
	}
	if _, err := os.Lstat(filepath.Join(project, "answer.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first change not rolled back: %v", err)
	}
	task, ok := svc.Queue.Get(job)
	if !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("lost pending work: %+v", task)
	}
	testutil.FailErr(t, "reconnect worker result", os.Rename(root+".held", root))
}

// A merged status alone cannot prove that every edit made it to the project.
func checkSavedCaptureRetention(t *testing.T, store *db.Store, baselines *workspacebaseline.Store, project, baseline, overlay string) {
	t.Helper()
	ctx := t.Context()
	orphan := testbaseline.Durable(t, "root", store, "captured", project)
	old := time.Unix(1000000000, 0)
	for _, path := range []string{baseline, overlay, orphan} {
		id, err := workspacebaseline.ID(path)
		testutil.FailErr(t, "manifest identity", err)
		_, err = store.ExecContext(ctx, "UPDATE worker_baselines SET created_at = ? WHERE id = ?", old.UTC().Format(time.RFC3339), id)
		testutil.FailErr(t, "age manifest", err)
		testutil.FailErr(t, "age file", os.Chtimes(path, old, old))
	}
	testutil.FailErr(t, "discard only if unpublished", baselines.Discard(ctx, overlay))
	testutil.FailErr(t, "prune old captures", baselines.Prune(ctx))
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced capture survived: %v", err)
	}
	roots := []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}
	var files []string
	err := workspacebaseline.EachOverlayChange(ctx, baseline, overlay, roots, func(change workspacebaseline.OverlayChange) error {
		body, err := change.Body(change.Final.SHA256)
		files = append(files, change.Rel+"="+string(body))
		return err
	})
	testutil.FailErr(t, "read retained capture", err)
	if len(files) != 1 || files[0] != "answer.txt=captured" {
		t.Fatalf("saved capture = %v", files)
	}
}
