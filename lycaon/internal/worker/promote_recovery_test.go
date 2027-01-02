package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// testPromoteCrashAfterCommit crashes between CommitPromotion and tx.close and
// recovers through the boot entry, whose only commit evidence is the job row.
func testPromoteCrashAfterCommit(t *testing.T) {
	ctx := t.Context()
	setup := func(t *testing.T, id string, status api.WorkerMergeStatus) (*MergeService, *promoteCrashFixture) {
		t.Helper()
		sqlDB := testdbfixture.Open(t, "store.db")
		queueServices := NewSQLServices(sqlDB, 8)
		queue := queueServices.Queue
		root := t.TempDir()
		testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, root)
		_, err := queue.Enqueue(ctx, api.WorkerTask{ID: id, ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: root, AgentType: "implementer", Prompt: "p", Brief: "b", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
		testutil.FailErr(t, "enqueue", err)
		testdbseed.SetWorkerMergeStatus(t, sqlDB, id, status)
		svc := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: t.TempDir()}
		task, ok := queue.reads.Get(id)
		if !ok {
			t.Fatal("job not found")
		}
		f := newPromoteCrashFixtureIn(t, promoteTestDir(t, svc, task))
		f.task.ID = id
		if err := f.run(t, -1, nil); err != nil {
			t.Fatalf("apply: %v", err)
		}
		return svc, f
	}
	assertLanded := func(t *testing.T, f *promoteCrashFixture) {
		t.Helper()
		if raw, err := os.ReadFile(f.edited); err != nil || string(raw) != "new-edit\n" {
			t.Fatalf("landed edit = %q, %v", raw, err)
		}
		if raw, err := os.ReadFile(f.created); err != nil || string(raw) != "new-created\n" {
			t.Fatalf("landed create = %q, %v", raw, err)
		}
	}
	for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected} {
		t.Run(string(status)+" job settles without rollback", func(t *testing.T) {
			svc, f := setup(t, "job-ended", status)
			testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
			if _, err := os.Lstat(f.txDir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("transaction survived settlement: %v", err)
			}
			assertLanded(t, f)
			alias, err := os.Stat(f.alias)
			testutil.FailErr(t, "stat alias", err)
			if !os.SameFile(alias, f.originA) {
				t.Fatal("alias lost the original inode")
			}
		})
	}
	for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusPending, api.WorkerMergeStatusAborted} {
		t.Run(string(status)+" job keeps its rollback authority", func(t *testing.T) {
			svc, f := setup(t, "job-uncommitted", status)
			testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
			if _, err := os.Lstat(f.journalPath()); err != nil {
				t.Fatalf("uncommitted journal removed: %v", err)
			}
			if _, err := os.Lstat(f.slot("edited.sh")); err != nil {
				t.Fatalf("uncommitted slot removed: %v", err)
			}
		})
	}
	t.Run("journal without a known job is kept", func(t *testing.T) {
		svc, f := setup(t, "job-known", api.WorkerMergeStatusMerged)
		foreign := filepath.Join(promoteTransactionDir(f.dataDir, "job-unknown"), "transaction.json")
		_, err := beginPromoteTransaction(f.dataDir, "job-unknown", nil)
		testutil.FailErr(t, "write foreign journal", err)
		testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
		if _, err := os.Lstat(foreign); err != nil {
			t.Fatalf("journal of an unknown job removed: %v", err)
		}
	})
	t.Run("journal copied from another job is kept", func(t *testing.T) {
		svc, f := setup(t, "job-merged", api.WorkerMergeStatusMerged)
		raw, err := os.ReadFile(f.journalPath())
		testutil.FailErr(t, "read journal", err)
		misnamed := filepath.Join(promoteTransactionDir(f.dataDir, "job-other"), "transaction.json")
		testutil.FailErr(t, "mkdir misnamed", os.MkdirAll(filepath.Dir(misnamed), 0o700))
		testutil.FailErr(t, "write misnamed journal", os.WriteFile(misnamed, raw, 0o600))
		testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
		if _, err := os.Lstat(misnamed); err != nil {
			t.Fatalf("misnamed journal removed: %v", err)
		}
	})
	t.Run("slots without a journal are inert", func(t *testing.T) {
		svc, f := setup(t, "job-closed", api.WorkerMergeStatusMerged)
		testutil.FailErr(t, "drop journal", os.Remove(f.journalPath()))
		testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
		if _, err := os.Lstat(f.txDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("inert slots survived: %v", err)
		}
	})
}

// rewriteDevice changes an identity's leading device number, as a reboot may.
func rewriteDevice(t *testing.T, identity string) string {
	t.Helper()
	device, rest, ok := strings.Cut(identity, ":")
	if !ok {
		t.Fatalf("identity %q has no device field", identity)
	}
	return "9" + device + ":" + rest
}

func TestPromoteRecoverySurvivesDeviceNumberChange(t *testing.T) {
	crashed := func(t *testing.T) *promoteCrashFixture {
		t.Helper()
		f := newPromoteCrashFixture(t)
		if err := f.run(t, 5, nil); err != nil {
			t.Fatalf("crash: %v", err)
		}
		document := f.readJournalDocument(t)
		for _, raw := range document["roots"].(map[string]any) {
			root := raw.(map[string]any)
			root["identity"] = rewriteDevice(t, root["identity"].(string))
		}
		for _, raw := range document["targets"].([]any) {
			before := raw.(map[string]any)["before"].(map[string]any)
			if group, ok := before["hard_link_group"].(string); ok && group != "" {
				before["hard_link_group"] = rewriteDevice(t, group)
			}
		}
		f.writeJournalDocument(t, document)
		return f
	}
	t.Run("valid recovery proceeds and restores the inode", func(t *testing.T) {
		crashed(t).assertSettlesAndRetries(t)
	})
	t.Run("replaced slot refuses", func(t *testing.T) {
		f := crashed(t)
		testutil.FailErr(t, "remove slot", os.Remove(f.slot("edited.sh")))
		testutil.FailErr(t, "replace slot", os.WriteFile(f.slot("edited.sh"), []byte("old-edit\n"), 0o750))
		testutil.FailErr(t, "chmod slot", os.Chmod(f.slot("edited.sh"), 0o750))
		if _, err := recoverPromoteTransaction(t.Context(), f.dataDir, f.task.ID, f.promote, f.task); err == nil {
			t.Fatal("recovery accepted a replaced entry")
		}
	})
	t.Run("replaced primary refuses", func(t *testing.T) {
		f := crashed(t)
		testutil.FailErr(t, "remove primary", os.Remove(f.edited))
		testutil.FailErr(t, "replace primary", os.WriteFile(f.edited, []byte("external\n"), 0o750))
		if _, err := recoverPromoteTransaction(t.Context(), f.dataDir, f.task.ID, f.promote, f.task); err == nil {
			t.Fatal("recovery accepted a replaced entry")
		}
		if raw, err := os.ReadFile(f.edited); err != nil || string(raw) != "external\n" {
			t.Fatalf("refusal overwrote primary: %q %v", raw, err)
		}
	})
	t.Run("primary replaced with the original bytes relinks the retained inode", func(t *testing.T) {
		f := crashed(t)
		testutil.FailErr(t, "remove primary", os.Remove(f.edited))
		testutil.FailErr(t, "replace primary", os.WriteFile(f.edited, []byte("old-edit\n"), 0o750))
		testutil.FailErr(t, "chmod primary", os.Chmod(f.edited, 0o750))
		f.assertSettlesAndRetries(t)
	})
}

// cancelAfterRepair cancels the sweep's context once it releases a repaired
// lease and keeps listing on its own, so a sweep that waited after repairing
// would return the cancellation instead of finishing.
type cancelAfterRepair struct {
	MergeStore
	cancel context.CancelFunc
}

func (s cancelAfterRepair) ReleaseMergeApply(ctx context.Context, jobID, claimToken string) error {
	defer s.cancel()
	return s.MergeStore.ReleaseMergeApply(ctx, jobID, claimToken)
}

func (s cancelAfterRepair) ListMergeApplying(ctx context.Context) ([]string, error) {
	return s.MergeStore.ListMergeApplying(context.WithoutCancel(ctx))
}

// A sweep that repairs every expired promotion lists again at once and ends;
// it waits a lease interval only while a remaining lease is live.
func TestRecoverOrphanedMergeAppliesEndsWithoutWaitingAfterRepair(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")
	queueServices := NewSQLServices(sqlDB, 8)
	queue := queueServices.Queue
	root := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, root)
	id, err := queue.Enqueue(t.Context(), api.WorkerTask{ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: root, AgentType: "implementer", Prompt: "p", Brief: "b"})
	testutil.FailErr(t, "enqueue", err)
	_, err = sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'applying', merge_claim_token = 'crashed',
		merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, id)
	testutil.FailErr(t, "leave a crashed promotion", err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc := &MergeService{Queue: queue.reads, Branches: queue.Branches, Store: cancelAfterRepair{MergeStore: queueServices.Promotions, cancel: cancel}, DataDir: t.TempDir()}
	testutil.FailErr(t, "recover", svc.RecoverOrphanedMergeApplies(ctx))
	if task, ok := queue.reads.Get(id); !ok || task.MergeStatus == api.WorkerMergeStatusApplying {
		t.Fatalf("crashed promotion left applying: %+v", task)
	}
}

func TestGivingUpRecoveredWorkRequiresTheCurrentClaim(t *testing.T) {
	ctx := t.Context()
	store := obligationTestStore(t)
	const id = "recover-claim"
	old := insertApplyingWorker(t, store, id, t.TempDir())
	testutil.FailErr(t, "release", store.ReleaseMergeApply(ctx, id, old))
	current, won, err := store.BeginMergeApply(ctx, id)
	if err != nil || !won {
		t.Fatalf("new apply: won=%v err=%v", won, err)
	}
	giveUp := func(token string) error {
		return store.SetMergeStatuses(ctx, []MergeStatusUpdate{{JobID: id, ClaimToken: token, Status: api.WorkerMergeStatusRejected}})
	}
	if err := giveUp(old); !errors.Is(err, errMergeApplyClaimLost) {
		t.Fatalf("stale removal: %v", err)
	}
	if renewed, err := store.RenewMergeApply(ctx, id, current); err != nil || !renewed {
		t.Fatalf("stale removal displaced the current claim: renewed=%v err=%v", renewed, err)
	}
	testutil.FailErr(t, "give up current apply", giveUp(current))
	task, err := store.queries.GetWorkerJob(ctx, id)
	if err != nil || task.MergeStatus.String != string(api.WorkerMergeStatusRejected) || task.MergeClaimToken.Valid {
		t.Fatalf("rejected work: status=%v claimed=%v err=%v", task.MergeStatus, task.MergeClaimToken.Valid, err)
	}
}

// What an interrupted merge left is reported without a change to it, for the
// record of this build and for the one of the released build. A file that
// cannot be read any more is reported too.
func TestInspectionNamesWhatRecoveryCannotRestore(t *testing.T) {
	for _, record := range []string{"current", "shipped"} {
		for _, state := range []string{"merged", "edited since", "folder gone"} {
			t.Run(record+"/"+state, func(t *testing.T) {
				root, dataDir := filepath.Join(t.TempDir(), "project"), t.TempDir()
				task := &api.WorkerTask{ID: "job-left", WorkspacePath: root, WorkspaceRoot: filepath.Join(t.TempDir(), "branch")}
				testutil.FailErr(t, "create the folder", os.Mkdir(root, 0o755))
				primary := filepath.Join(root, "a.txt ")
				testutil.FailErr(t, "seed", os.WriteFile(primary, []byte("old\n"), 0o644))
				testutil.FailErr(t, "set the mode", os.Chmod(primary, 0o644))
				promote := PromoteRootsForTask(task, nil)
				if record == "shipped" {
					path := shippedPromoteJournalPath(dataDir, task.ID)
					testutil.FailErr(t, "create journals", os.MkdirAll(filepath.Dir(path), 0o700))
					testutil.FailErr(t, "write the journal", os.WriteFile(path, fmt.Appendf(nil,
						`{"version":1,"job_id":%q,"mutations":[{"path":"a.txt ","original":"b2xkCg==","original_exists":true,"original_mode":420,"target_sha256":%q,"target_exists":true,"target_mode":420}]}`,
						task.ID, contentSHA256([]byte("new\n"))), 0o600))
					testutil.FailErr(t, "merge", os.WriteFile(primary, []byte("new\n"), 0o644))
				} else {
					tx, err := beginPromoteTransaction(dataDir, task.ID, []promoteMutation{{
						path: "a.txt ", original: checkpoint.HeldContent([]byte("old\n")), originalExists: true, originalMode: 0o644,
						target: checkpoint.HeldContent([]byte("new\n")), targetExists: true,
					}})
					testutil.FailErr(t, "begin", err)
					testutil.FailErr(t, "merge", tx.apply(t.Context(), promote, task))
				}
				switch state {
				case "edited since":
					testutil.FailErr(t, "edit", os.WriteFile(primary, []byte("mine\n"), 0o644))
				case "folder gone":
					testutil.FailErr(t, "take the folder away", os.Rename(root, root+"-elsewhere"))
				}

				remains := inspectPromoteTransaction(dataDir, task.ID, promote, task)
				if len(remains.Changed) != 1 || !slices.Contains([]string{primary, resolved(t, primary)}, remains.Changed[0]) {
					t.Errorf("changed = %q; want %q", remains.Changed, primary)
				}
				_, err := recoverPromoteTransaction(t.Context(), dataDir, task.ID, promote, task)
				if restores := state == "merged"; (remains.Blocked == nil) != restores || (err == nil) != restores {
					t.Errorf("blocked = %v, recovery = %v; want both to allow it: %v", remains.Blocked, err, restores)
				}
			})
		}
	}
}

func resolved(t *testing.T, path string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(path)))
	testutil.FailErr(t, "resolve the folder", err)
	return filepath.Join(dir, filepath.Base(filepath.Dir(path)), filepath.Base(path))
}

func TestRecoveryKeepsClaimsWithUnreadableEvidence(t *testing.T) {
	for _, failure := range []string{"roots", "journal", "store", "redirected record", "wrong job"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			f := overlayNewSQLFixture(t, map[string][]byte{"a": []byte("old")})
			id := "expired"
			f.seedPendingWorker(t, id, []string{"a"}, map[string][]byte{"a": []byte("new")}, nil)
			task, ok := f.svcs.Tasks.Get(id)
			if !ok {
				t.Fatal("missing worker")
			}
			dir := promoteTestDir(t, f.merge, task)
			_, ok, err := f.svcs.Promotions.BeginMergeApply(ctx, id)
			testutil.FailErr(t, "claim", err)
			if !ok {
				t.Fatal("missing claim")
			}
			_, err = beginPromoteTransaction(dir, id, nil)
			testutil.FailErr(t, "record transaction", err)
			_, err = f.sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?", id)
			testutil.FailErr(t, "expire claim", err)
			var path string
			switch failure {
			case "roots":
				path = enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
			case "journal":
				path = promoteTransactionDir(dir, id)
			case "store":
				path = dir
			case "redirected record", "wrong job":
				path = filepath.Join(promoteTransactionDir(dir, id), "transaction.json")
			}
			testutil.FailErr(t, "set aside original", os.Rename(path, path+".held"))
			switch failure {
			case "redirected record":
				testutil.FailErr(t, "redirect evidence", os.Symlink(path+".held", path))
			case "wrong job":
				_, err := beginPromoteTransaction(dir, "other", nil)
				testutil.FailErr(t, "prepare other promotion", err)
				testutil.FailErr(t, "exchange evidence", os.Rename(filepath.Join(promoteTransactionDir(dir, "other"), "transaction.json"), path))
			default:
				testutil.FailErr(t, "make inaccessible", os.WriteFile(path, []byte("blocked"), 0600))
			}
			_, err = f.merge.reclaimOrphanedApply(ctx, task, id)
			current, ok := f.svcs.Tasks.Get(id)
			if err == nil || !ok || current.MergeStatus != api.WorkerMergeStatusApplying {
				t.Fatalf("interrupted claim = %+v, found %v, error %v", current, ok, err)
			}
		})
	}
}

func TestPromotionUsesOneHostJournal(t *testing.T) {
	for _, scenario := range []string{"start", "linked lock", "linked journals", "same", "moved", "both", "both here", "duplicate", "unknown", "no journal", "untrusted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := overlayNewSQLFixture(t, map[string][]byte{"a": []byte("old")})
			const id = "job"
			f.seedPendingWorker(t, id, []string{"a"}, map[string][]byte{"a": []byte("new")}, nil)
			task, ok := f.svcs.Tasks.Get(id)
			if !ok {
				t.Fatal("worker not found")
			}
			primary := filepath.Join(f.primary, "a")
			dir := promoteTestDir(t, f.merge, task)
			path := task.WorkspacePath
			if scenario == "moved" {
				path = filepath.Join(filepath.Dir(path), "previous")
			}
			previous := project.PathKeyedHostDataDir(f.dataDir, path)
			check := func(want string, status api.WorkerMergeStatus) {
				t.Helper()
				got, err := os.ReadFile(primary)
				testutil.FailErr(t, "read primary", err)
				current, ok := f.svcs.Tasks.Get(id)
				if !ok || string(got) != want || current.MergeStatus != status {
					t.Fatalf("project %q, worker %+v want %q and %s", got, current, want, status)
				}
			}
			if scenario == "linked lock" || scenario == "linked journals" {
				destination := t.TempDir()
				if scenario == "linked lock" {
					testutil.FailErr(t, "redirect lock", os.Symlink(filepath.Join(destination, "lock"), filepath.Join(dir, "promote.lock")))
				} else {
					testutil.FailErr(t, "redirect journals", os.Symlink(destination, filepath.Join(dir, promoteTransactionsDirName)))
				}
				if _, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{}); err == nil {
					t.Error("promotion used redirected storage")
				}
				entries, err := os.ReadDir(destination)
				testutil.FailErr(t, "inspect other directory", err)
				if len(entries) != 0 {
					t.Errorf("promotion wrote outside project storage: %v", entries)
				}
				check("old", api.WorkerMergeStatusPending)
				return
			}
			if scenario == "start" {
				testutil.FailErr(t, "move store", os.Rename(dir, dir+".held"))
				testutil.FailErr(t, "block store", os.WriteFile(dir, []byte("block"), 0600))
				if _, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", nil); err == nil {
					t.Error("preview acquired alternate lock")
				}
				if _, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{}); err == nil {
					t.Error("promotion used alternate lock")
				}
				check("old", api.WorkerMergeStatusPending)
				return
			}
			_, ok, err := f.svcs.Promotions.BeginMergeApply(ctx, id)
			testutil.FailErr(t, "claim", err)
			if !ok {
				t.Fatal("worker not claimed")
			}
			_, err = f.sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?", id)
			testutil.FailErr(t, "expire", err)
			writeJournal := func(store string) {
				t.Helper()
				p := shippedPromoteJournalPath(store, id)
				testutil.FailErr(t, "make transaction folder", os.MkdirAll(filepath.Dir(p), 0700))
				body := fmt.Sprintf(`{"version":1,"job_id":"job","mutations":[{"path":"a","original":"b2xk","original_exists":true,"original_mode":420,"target_sha256":%q,"target_exists":true,"target_mode":420}]}`, contentSHA256([]byte("new")))
				testutil.FailErr(t, "write transaction", os.WriteFile(p, []byte(body), 0600))
			}
			if scenario == "no journal" {
				testutil.FailErr(t, "hide roots", os.Rename(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), filepath.Join(f.dataDir, "held")))
			} else {
				testutil.FailErr(t, "partial promotion", os.WriteFile(primary, []byte("new"), 0644))
				testutil.FailErr(t, "set mode", os.Chmod(primary, 0644))
				switch scenario {
				case "unknown":
					testutil.FailErr(t, "block old store", os.WriteFile(previous, []byte("block"), 0600))
				case "both here":
					_, err := beginPromoteTransaction(dir, id, nil)
					testutil.FailErr(t, "record current transaction", err)
					writeJournal(dir)
				case "untrusted":
					writeJournal(f.primary)
					testutil.FailErr(t, "link untrusted store", os.Symlink(f.primary, previous))
				default:
					writeJournal(previous)
				}
				if scenario == "both" {
					_, err := beginPromoteTransaction(dir, id, nil)
					testutil.FailErr(t, "record current transaction", err)
				}
				if scenario == "duplicate" {
					writeJournal(dir)
				}
			}
			_, err = f.merge.reclaimOrphanedApply(ctx, task, id)
			switch scenario {
			case "both", "both here", "duplicate", "unknown", "untrusted":
				if scenario == "both" {
					if got, found, err := checkpoint.ReadTransactionID(promoteTransactionDir(dir, id)); err != nil || !found || got != promoteTransactionID(id) {
						t.Fatalf("current journal after recovery: %q, found %v, error %v", got, found, err)
					}
					if got, found, err := readShippedPromoteJournal(shippedPromoteJournalPath(previous, id)); err != nil || !found || got.JobID != id {
						t.Fatalf("shipped journal after recovery: %+v, found %v, error %v", got, found, err)
					}
				}
				if err == nil {
					t.Error("accepted incomplete or duplicate evidence")
				}
				check("new", api.WorkerMergeStatusApplying)
			default:
				testutil.FailErr(t, "recover", err)
				check("old", api.WorkerMergeStatusPending)
			}
		})
	}
}

func promoteTestDir(t *testing.T, svc *MergeService, task *api.WorkerTask) string {
	t.Helper()
	dir, err := svc.landings().dirFor(task)
	testutil.FailErr(t, "promotion directory", err)
	return dir
}
