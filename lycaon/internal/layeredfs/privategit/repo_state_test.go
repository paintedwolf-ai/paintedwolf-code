package privategit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestDurableRepoRecordFailClosedAcrossRestart(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*testing.T){
		"malformed_and_unknown_records_fail_closed_and_remain_preserved":                                     repoRecordMalformedAndUnknownRecordsFailClosedAndRemainPreserved,
		"denied_read_fails_closed_across_restart":                                                            repoRecordDeniedReadFailsClosedAcrossRestart,
		"injected_publication_failure_prevents_readiness_and_no_source_fallback":                             repoRecordInjectedPublicationFailurePreventsReadinessAndNoSourceFallback,
		"removed_source_git_with_prior_private_history_and_absent_record_preserves_evidence":                 repoRecordRemovedSourceGitWithPriorPrivateHistoryAndAbsentRecordPreservesEvidence,
		"prior_failure_with_missing_source_and_failing_write_hook_rejects_write_intent":                      repoRecordPriorFailureWithMissingSourceAndFailingWriteHookRejectsWriteIntent,
		"restart_immediately_after_established_publication_failure_preserves_intent":                         repoRecordRestartImmediatelyAfterEstablishedPublicationFailurePreservesIntent,
		"unknown_stale_leases_and_missing_non_head_dependencies_fail_closed":                                 repoRecordUnknownStaleLeasesAndMissingNonHeadDependenciesFailClosed,
		"materialized_and_canonical_symlink_aliases_accepted_while_lookalikes_and_mounted_worktree_rejected": repoRecordMaterializedAndCanonicalSymlinkAliasesAcceptedWhileLookalikesAndMountedWorktreeRejected,
		"persisted_leases_participate_in_gc_before_view_reattachment_and_fail_closed_on_invalid_lease_files": repoRecordPersistedLeasesParticipateInGcBeforeViewReattachmentAndFailClosedOnInvalidLeaseFiles,
		"release_lease_propagates_remove_error_and_preserves_retention_across_restart":                       repoRecordReleaseLeasePropagatesRemoveErrorAndPreservesRetentionAcrossRestart,
		"established_repo_with_malformed_or_unreadable_refs_or_index_fails_closed":                           repoRecordEstablishedRepoWithMalformedOrUnreadableRefsOrIndexFailsClosed,
	} {
		t.Run(name, run)
	}
}

func repoRecordMalformedAndUnknownRecordsFailClosedAndRemainPreserved(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "invalid_json",
			payload: `{"format_version":1,"repo_rel":".",`,
		},
		{
			name:    "unknown_field",
			payload: `{"format_version":1,"repo_rel":".","status":"no_source_repo","extra":true}`,
		},
		{
			name:    "unsupported_format_version",
			payload: `{"format_version":99,"repo_rel":".","status":"no_source_repo"}`,
		},
		{
			name:    "mismatched_repo_rel",
			payload: `{"format_version":1,"repo_rel":"other","status":"no_source_repo"}`,
		},
		{
			name:    "unknown_status",
			payload: `{"format_version":1,"repo_rel":".","status":"mystery"}`,
		},
		{
			name:    "established_missing_private_git_dir",
			payload: `{"format_version":1,"repo_rel":".","status":"established","lease_id":"lease-1"}`,
		},
		{
			name:    "trailing_tokens",
			payload: `{"format_version":1,"repo_rel":".","status":"no_source_repo"}{"trailing":1}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srcDir := t.TempDir()
			gittest.Init(t, srcDir)
			testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
			gittest.CommitAll(t, srcDir, "initial")

			backingRoot := t.TempDir()
			mgr1 := newTestManager(t, backingRoot)
			core1 := newMountedViewWithManager(t, mgr1, "view-malformed", srcDir)
			qp := func(rel string) layeredfs.QualifiedPath {
				return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
			}
			_, err := core1.ReadFile(qp(".git/HEAD"))
			testutil.FailErr(t, "establish private git", err)

			// Remove source .git and write malformed record before simulating restart.
			testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
			recPath := durableRepoStatePath(mgr1, "view-malformed", ".")
			testutil.FailErr(t, "write malformed record", os.WriteFile(recPath, []byte(tc.payload), 0o600))

			mgr2 := newTestManager(t, backingRoot)
			core2 := newMountedViewWithManager(t, mgr2, "view-malformed", srcDir)

			if _, sErr := core2.Stat(qp(".git/HEAD")); !errors.Is(sErr, layeredfs.ErrGitPending) || !errors.Is(sErr, ErrInvalidRepoStateRecord) {
				t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on Stat, got %v", sErr)
			}
			if _, wErr := core2.WriteFile(qp(".git/HEAD"), []byte("ref: refs/heads/evil\n"), 0o644); !errors.Is(wErr, layeredfs.ErrGitPending) || !errors.Is(wErr, ErrInvalidRepoStateRecord) {
				t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on WriteFile, got %v", wErr)
			}
			// Verify malformed record was preserved on disk without being overwritten.
			afterRaw, rErr := os.ReadFile(recPath)
			testutil.FailErr(t, "read preserved record", rErr)
			if string(afterRaw) != tc.payload {
				t.Fatalf("malformed record was mutated: got %q, want %q", string(afterRaw), tc.payload)
			}
		})
	}
}

func repoRecordDeniedReadFailsClosedAcrossRestart(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 0000 read denial requires non-root POSIX process")
	}
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingRoot := t.TempDir()
	mgr1 := newTestManager(t, backingRoot)
	core1 := newMountedViewWithManager(t, mgr1, "view-denied", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	_, err := core1.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "establish private git", err)

	testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
	recPath := durableRepoStatePath(mgr1, "view-denied", ".")
	testutil.FailErr(t, "chmod 0000 record", os.Chmod(recPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(recPath, 0o600) })

	mgr2 := newTestManager(t, backingRoot)
	core2 := newMountedViewWithManager(t, mgr2, "view-denied", srcDir)

	if _, sErr := core2.Stat(qp(".git/HEAD")); !errors.Is(sErr, layeredfs.ErrGitPending) || !errors.Is(sErr, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on denied Stat, got %v", sErr)
	}
	if _, mErr := core2.Mkdir(qp(".git"), 0o755); !errors.Is(mErr, layeredfs.ErrGitPending) || !errors.Is(mErr, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on denied Mkdir(.git), got %v", mErr)
	}
}

func repoRecordInjectedPublicationFailurePreventsReadinessAndNoSourceFallback(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingRoot := t.TempDir()
	mgr := newTestManager(t, backingRoot)
	mgr.cfg.FailRepoStateWriteHook = func(_, _, _ string) error {
		return errors.New("injected repo-state write failure")
	}
	core := newMountedViewWithManager(t, mgr, "view-pub-fail", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	// Established write failure must block readiness.
	if _, err := core.ReadFile(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord when established record write fails, got %v", err)
	}
	// Remove source .git and clear hook: prior failure must prevent reclassification as no_source_repo.
	testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
	mgr.cfg.FailRepoStateWriteHook = nil
	if _, err := core.Mkdir(qp(".git"), 0o755); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on Mkdir(.git) after failed established-state write, got %v", err)
	}

	// Non-repository write failure must also block fallback creation in Core.
	_, err := core.Mkdir(qp("sub"), 0o755)
	testutil.FailErr(t, "mkdir sub", err)
	mgr.cfg.FailRepoStateWriteHook = func(_, _, _ string) error {
		return errors.New("injected no_source_repo write failure")
	}
	if _, err := core.Mkdir(qp("sub/.git"), 0o755); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord when no_source_repo record write fails, got %v", err)
	}
}

func repoRecordRemovedSourceGitWithPriorPrivateHistoryAndAbsentRecordPreservesEvidence(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingRoot := t.TempDir()
	mgr1 := newTestManager(t, backingRoot)
	core1 := newMountedViewWithManager(t, mgr1, "view-prior-ev", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	headBytes, err := core1.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "establish private git", err)

	waitForKeepers(t, mgr1, "view-prior-ev")

	// Remove both source .git AND the durable record file, leaving only the established private .git on disk.
	testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
	recPath := durableRepoStatePath(mgr1, "view-prior-ev", ".")
	testutil.FailErr(t, "remove durable record", os.Remove(recPath))

	// Simulate restart with a fresh Manager on the same backingRoot.
	mgr2 := newTestManager(t, backingRoot)
	core2 := newMountedViewWithManager(t, mgr2, "view-prior-ev", srcDir)

	// Must preserve existing private .git evidence and reconstruct established durable record rather
	// than overwriting as no_source_repo.
	gotHead, rErr := core2.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "ReadFile(.git/HEAD) from preserved private evidence", rErr)
	if string(gotHead) != string(headBytes) {
		t.Fatalf("got HEAD %q, want %q", string(gotHead), string(headBytes))
	}
	view2, vErr := getManagedView(mgr2, "view-prior-ev")
	testutil.FailErr(t, "getManagedView mgr2", vErr)
	rec, ok, dErr := readDurableRepoRecord(mgr2, view2, "view-prior-ev", ".")
	if dErr != nil || !ok || rec.Status != repoStatusEstablished {
		t.Fatalf("expected reconstructed durable status %q, got rec=%+v ok=%v err=%v", repoStatusEstablished, rec, ok, dErr)
	}

	// And if the retained object store is subsequently corrupted across another restart with the record
	// removed again, it must fail closed.
	testutil.FailErr(t, "remove durable record again", os.Remove(recPath))
	testutil.FailErr(t, "remove store objectsDir", os.RemoveAll(mgr2.Store().ObjectsDir()))

	mgr3 := newTestManager(t, backingRoot)
	// Remove the newly created empty objectsDir on mgr3 to simulate store loss after restart.
	testutil.FailErr(t, "remove mgr3 store objectsDir", os.RemoveAll(mgr3.Store().ObjectsDir()))
	core3 := newMountedViewWithManager(t, mgr3, "view-prior-ev", srcDir)
	if _, err := core3.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on WriteFile(.git/config) when private evidence exists and store fails, got %v", err)
	}
}

func repoRecordPriorFailureWithMissingSourceAndFailingWriteHookRejectsWriteIntent(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingRoot := t.TempDir()
	mgr := newTestManager(t, backingRoot)
	mgr.cfg.FailRepoStateWriteHook = func(_, _, _ string) error {
		return errors.New("persistent repo-state write failure")
	}
	core := newMountedViewWithManager(t, mgr, "view-prior-fail-hook", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	// Initial read fails when publishing established record.
	if _, err := core.ReadFile(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on initial read, got %v", err)
	}
	// Remove source .git while FailRepoStateWriteHook is STILL failing on "failed" record persistence.
	testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

	for _, op := range []struct {
		name string
		fn   func() error
	}{
		{
			name: "Mkdir(.git)",
			fn: func() error {
				_, err := core.Mkdir(qp(".git"), 0o755)
				return err
			},
		},
		{
			name: "WriteFile(.git/HEAD)",
			fn: func() error {
				_, err := core.WriteFile(qp(".git/HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
				return err
			},
		},
	} {
		err := op.fn()
		if !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrInvalidRepoStateRecord) || errors.Is(err, ErrNoSourceRepository) {
			t.Fatalf("%s: expected ErrGitPending + ErrInvalidRepoStateRecord (and never ErrNoSourceRepository), got %v", op.name, err)
		}
	}
}

func repoRecordRestartImmediatelyAfterEstablishedPublicationFailurePreservesIntent(t *testing.T) {
	t.Parallel()
	// Case A: Source .git is removed immediately after publication failure, before any retry or failure-record write.
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	backingRoot := t.TempDir()
	mgr1 := newTestManager(t, backingRoot)
	mgr1.cfg.FailRepoStateWriteHook = func(_, _, status string) error {
		if status == string(repoStatusEstablished) {
			return errors.New("injected established record write failure")
		}
		return nil
	}
	core1 := newMountedViewWithManager(t, mgr1, "view-immediate-restart", srcDir)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	if _, err := core1.ReadFile(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrInvalidRepoStateRecord) {
		t.Fatalf("expected ErrGitPending + ErrInvalidRepoStateRecord on initial read, got %v", err)
	}
	if _, err := os.Stat(repoInitIntentPath(mgr1, "view-immediate-restart", ".")); err != nil {
		t.Fatalf("expected durable init intent marker to remain on disk after publication failure: %v", err)
	}

	// Remove source .git and restart immediately with a fresh Manager (before any retry on mgr1).
	testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))
	mgr2 := newTestManager(t, backingRoot)
	core2 := newMountedViewWithManager(t, mgr2, "view-immediate-restart", srcDir)

	if _, err := core2.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on Stat(.git/HEAD) across immediate restart with missing source, got %v", err)
	}
	if _, err := core2.Mkdir(qp(".git"), 0o755); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on Mkdir(.git) across immediate restart with missing source, got %v", err)
	}
	if _, err := core2.WriteFile(qp(".git/HEAD"), []byte("ref: refs/heads/main\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on WriteFile(.git/HEAD) across immediate restart with missing source, got %v", err)
	}

	// Case B: When source .git remains intact across immediate restart, a fresh Manager recovers cleanly
	// and clears the intent marker.
	srcKeep := t.TempDir()
	gittest.Init(t, srcKeep)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcKeep, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcKeep, "initial")

	backingKeep := t.TempDir()
	mgrKeep1 := newTestManager(t, backingKeep)
	mgrKeep1.cfg.FailRepoStateWriteHook = func(_, _, _ string) error {
		return errors.New("injected transient established write failure")
	}
	coreKeep1 := newMountedViewWithManager(t, mgrKeep1, "view-recover-restart", srcKeep)
	if _, err := coreKeep1.ReadFile(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("expected ErrGitPending on transient write failure, got %v", err)
	}
	mgrKeep2 := newTestManager(t, backingKeep)
	coreKeep2 := newMountedViewWithManager(t, mgrKeep2, "view-recover-restart", srcKeep)
	if _, err := coreKeep2.ReadFile(qp(".git/HEAD")); err != nil {
		t.Fatalf("expected clean recovery across restart when source .git remains intact, got %v", err)
	}
	if _, err := os.Stat(repoInitIntentPath(mgrKeep2, "view-recover-restart", ".")); !os.IsNotExist(err) {
		t.Fatalf("expected init intent marker to be removed after successful established publication, stat err=%v", err)
	}
}

func repoRecordUnknownStaleLeasesAndMissingNonHeadDependenciesFailClosed(t *testing.T) {
	t.Parallel()

	setupEstablishedRepo := func(t *testing.T, viewID string) (string, string, *Manager, *layeredfs.Core) {
		t.Helper()
		srcDir := t.TempDir()
		gittest.Init(t, srcDir)
		testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("tracked-blob-content\n"), 0o644))
		gittest.CommitAll(t, srcDir, "initial")
		gittest.Run(t, srcDir, "checkout", "-b", "side")
		testutil.FailErr(t, "write side.txt", os.WriteFile(filepath.Join(srcDir, "side.txt"), []byte("side-branch-blob\n"), 0o644))
		gittest.CommitAll(t, srcDir, "side commit")
		gittest.Run(t, srcDir, "checkout", "-")

		backingRoot := t.TempDir()
		mgr := newTestManager(t, backingRoot)
		core := newMountedViewWithManager(t, mgr, viewID, srcDir)
		qp := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"}
		_, err := core.ReadFile(qp)
		testutil.FailErr(t, "establish private git", err)
		waitForKeepers(t, mgr, viewID)
		return srcDir, backingRoot, mgr, core
	}

	// 1. Unknown lease ID in durable record fails closed when a process adopts the repository.
	{
		srcDir, backingRoot, mgr1, _ := setupEstablishedRepo(t, "view-unknown-lease")
		recPath := durableRepoStatePath(mgr1, "view-unknown-lease", ".")
		raw, err := os.ReadFile(recPath)
		testutil.FailErr(t, "read durable record", err)
		var rec durableRepoRecord
		testutil.FailErr(t, "unmarshal durable record", json.Unmarshal(raw, &rec))
		rec.LeaseID = "lease-view-999999"
		updated, err := json.Marshal(rec)
		testutil.FailErr(t, "marshal tampered record", err)
		testutil.FailErr(t, "write tampered record", os.WriteFile(recPath, updated, 0o600))
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		qp := func(rel string) layeredfs.QualifiedPath {
			return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
		}
		mgr2 := newTestManager(t, backingRoot)
		core2 := newMountedViewWithManager(t, mgr2, "view-unknown-lease", srcDir)
		if _, err := core2.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("restart unknown lease Stat: expected ErrGitPending + ErrCorruptObjectStore, got %v", err)
		}
		if _, err := core2.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("restart unknown lease WriteFile: expected ErrGitPending + ErrCorruptObjectStore, got %v", err)
		}
	}

	// 2. Stale/released lease ID fails closed when a process adopts the repository.
	{
		srcDir, backingRoot, mgr1, _ := setupEstablishedRepo(t, "view-stale-lease")
		view1, err := getManagedView(mgr1, "view-stale-lease")
		testutil.FailErr(t, "getManagedView", err)
		rec, ok, err := readDurableRepoRecord(mgr1, view1, "view-stale-lease", ".")
		if err != nil || !ok {
			t.Fatalf("readDurableRepoRecord: ok=%v err=%v", ok, err)
		}
		testutil.FailErr(t, "ReleaseLease", mgr1.Store().ReleaseLease(rec.LeaseID))
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		qp := func(rel string) layeredfs.QualifiedPath {
			return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
		}
		mgr2 := newTestManager(t, backingRoot)
		core2 := newMountedViewWithManager(t, mgr2, "view-stale-lease", srcDir)
		if _, err := core2.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("restart released lease Stat: expected ErrGitPending + ErrCorruptObjectStore, got %v", err)
		}
		if _, err := core2.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("restart released lease WriteFile: expected ErrGitPending + ErrCorruptObjectStore, got %v", err)
		}
	}

	// 3. Missing objects of the worker (tracked blob, root tree, non-HEAD branch commit) fail closed
	// while HEAD commit remains intact.
	for _, depSpec := range []struct {
		name string
		rev  string
	}{
		{name: "missing_tracked_blob", rev: "HEAD:work.txt"},
		{name: "missing_root_tree", rev: "HEAD^{tree}"},
		{name: "missing_non_head_branch_commit", rev: "refs/heads/work"},
	} {
		srcDir, backingRoot, mgr1, _ := setupEstablishedRepo(t, "view-"+depSpec.name)
		git := func(args ...string) string {
			t.Helper()
			out, err := NewGitExecutor(mgr1, "view-"+depSpec.name).Run(t.Context(), ".", args...)
			testutil.FailErr(t, "the worker's git", err)
			return strings.TrimSpace(out)
		}
		testutil.FailErr(t, "write work.txt", os.WriteFile(workerFile(t, mgr1, "view-"+depSpec.name, "work.txt"), []byte("work\n"), 0o644))
		git("add", "work.txt")
		git("commit", "-m", "work")
		git("branch", "work")
		git("commit", "--allow-empty", "-m", "more")
		oid, headOID := git("rev-parse", depSpec.rev), git("rev-parse", "HEAD")
		if oid == "" || oid == headOID {
			t.Fatalf("%s: expected non-empty non-HEAD oid, got oid=%q head=%q", depSpec.name, oid, headOID)
		}

		// Delete only the target loose object from the retained store; keep HEAD commit and objects/ directory intact.
		objPath := filepath.Join(mgr1.Store().ObjectsDir(), oid[:2], oid[2:])
		testutil.FailErr(t, "remove dependency object "+depSpec.name, os.Remove(objPath))
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		qp := func(rel string) layeredfs.QualifiedPath {
			return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
		}
		mgr2 := newTestManager(t, backingRoot)
		core2 := newMountedViewWithManager(t, mgr2, "view-"+depSpec.name, srcDir)
		if _, err := core2.Stat(qp(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("%s restart Stat: expected ErrGitPending + ErrCorruptObjectStore, got %v", depSpec.name, err)
		}
		if _, err := core2.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(err, layeredfs.ErrGitPending) || !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("%s restart WriteFile: expected ErrGitPending + ErrCorruptObjectStore, got %v", depSpec.name, err)
		}
	}
}

func repoRecordMaterializedAndCanonicalSymlinkAliasesAcceptedWhileLookalikesAndMountedWorktreeRejected(t *testing.T) {
	t.Parallel()
	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")

	baseDir := canonicalCleanPath(t.TempDir())
	realBacking := filepath.Join(baseDir, "real-backing")
	aliasBacking := filepath.Join(baseDir, "alias-backing")
	testutil.FailErr(t, "mkdir realBacking", os.MkdirAll(realBacking, 0o755))
	testutil.FailErr(t, "symlink aliasBacking", os.Symlink(realBacking, aliasBacking))

	realWT := filepath.Join(baseDir, "real-wt")
	aliasWT := filepath.Join(baseDir, "alias-wt")
	testutil.FailErr(t, "mkdir realWT", os.MkdirAll(realWT, 0o755))
	testutil.FailErr(t, "symlink aliasWT", os.Symlink(realWT, aliasWT))

	mgr := newTestManager(t, aliasBacking)
	matView := &managedView{
		viewID:           "view-mat-alias",
		trunkDir:         srcDir,
		worktreeDir:      aliasWT,
		canonWorktreeDir: canonicalCleanPath(aliasWT),
		materialized:     true,
		kernelMounted:    false,
	}
	if !isAllowedPrivateGitLocation(mgr, matView, "view-mat-alias", ".", filepath.Join(realWT, ".git")) {
		t.Fatalf("expected canonical materialized worktree .git to be accepted for symlinked worktreeDir")
	}
	if !isAllowedPrivateGitLocation(mgr, matView, "view-mat-alias", ".", filepath.Join(aliasWT, ".git")) {
		t.Fatalf("expected lexical materialized worktree .git to be accepted")
	}

	// Prove that distinct lookalike /tmp vs /private/tmp paths without symlink identity are rejected.
	lookalikeView := &managedView{
		viewID:           "view-lookalike",
		trunkDir:         srcDir,
		worktreeDir:      "/private/tmp/m14-distinct-lookalike-wt",
		canonWorktreeDir: "/private/tmp/m14-distinct-lookalike-wt",
		materialized:     true,
		kernelMounted:    false,
	}
	if !isAllowedPrivateGitLocation(mgr, lookalikeView, "view-lookalike", ".", "/private/tmp/m14-distinct-lookalike-wt/.git") {
		t.Fatalf("expected configured worktree .git to be accepted")
	}
	if isAllowedPrivateGitLocation(mgr, lookalikeView, "view-lookalike", ".", "/tmp/m14-distinct-lookalike-wt/.git") {
		t.Fatalf("expected unverified /tmp lookalike path to be rejected when canonWorktreeDir is /private/tmp/...")
	}

	// For a kernel-mounted view, the mounted worktree's .git is excluded from allowed durable locations.
	mntView := &managedView{
		viewID:        "view-mnt-excl",
		trunkDir:      srcDir,
		worktreeDir:   realWT,
		materialized:  false,
		kernelMounted: true,
	}
	if isAllowedPrivateGitLocation(mgr, mntView, "view-mnt-excl", ".", filepath.Join(realWT, ".git")) {
		t.Fatalf("expected kernel-mounted worktree .git to be excluded from allowed durable locations")
	}
	if !isAllowedPrivateGitLocation(mgr, mntView, "view-mnt-excl", ".", filepath.Join(canonicalCleanPath(realBacking), "privategit-mgr", "views", "view-mnt-excl", "private-git", "root", ".git")) {
		t.Fatalf("expected canonical backing private-git location to be accepted for kernel-mounted view")
	}
	if !isAllowedPrivateGitLocation(mgr, mntView, "view-mnt-excl", ".", filepath.Join(aliasBacking, "privategit-mgr", "views", "view-mnt-excl", "private-git", "root", ".git")) {
		t.Fatalf("expected lexical backing private-git location to be accepted for kernel-mounted view")
	}
}

func repoRecordPersistedLeasesParticipateInGcBeforeViewReattachmentAndFailClosedOnInvalidLeaseFiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcA := t.TempDir()
	gittest.Init(t, srcA)
	testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(srcA, "a.txt"), []byte("unique-view-a-blob\n"), 0o644))
	gittest.CommitAll(t, srcA, "commit A")
	headA := strings.TrimSpace(gittest.Run(t, srcA, "rev-parse", "HEAD"))

	srcB := t.TempDir()
	gittest.Init(t, srcB)
	testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(srcB, "b.txt"), []byte("unique-view-b-blob\n"), 0o644))
	gittest.CommitAll(t, srcB, "commit B")
	headB := strings.TrimSpace(gittest.Run(t, srcB, "rev-parse", "HEAD"))

	backingRoot := t.TempDir()
	mgr1 := newTestManager(t, backingRoot)
	core1A := newMountedViewWithManager(t, mgr1, "view-gc-a", srcA)
	core1B := newMountedViewWithManager(t, mgr1, "view-gc-b", srcB)
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}
	_, err := core1A.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "establish view-gc-a", err)
	_, err = core1B.ReadFile(qp(".git/HEAD"))
	testutil.FailErr(t, "establish view-gc-b", err)
	waitForKeepers(t, mgr1, "view-gc-a")
	waitForKeepers(t, mgr1, "view-gc-b")

	// Remove source .git directories so recovery relies strictly on retained store + private git.
	testutil.FailErr(t, "remove srcA .git", os.RemoveAll(filepath.Join(srcA, ".git")))
	testutil.FailErr(t, "remove srcB .git", os.RemoveAll(filepath.Join(srcB, ".git")))

	// Reopen store via a fresh Manager BEFORE reattaching any view, and run GC immediately.
	mgr2 := newTestManager(t, backingRoot)
	prunedBeforeAttach, err := mgr2.Store().CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage before view reattachment", err)
	if prunedBeforeAttach != 0 {
		t.Fatalf("expected 0 pruned objects before view reattachment, got %d", prunedBeforeAttach)
	}

	// Reattach ONLY view-gc-a while view-gc-b remains unattached, then run GC again.
	core2A := newMountedViewWithManager(t, mgr2, "view-gc-a", srcA)
	if _, err := core2A.ReadFile(qp(".git/HEAD")); err != nil {
		t.Fatalf("expected view-gc-a to recover after pre-attachment GC, got %v", err)
	}
	prunedPartialAttach, err := mgr2.Store().CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage with only view-gc-a reattached", err)
	if prunedPartialAttach != 0 {
		t.Fatalf("expected 0 pruned objects while view-gc-b lease is persisted on disk, got %d", prunedPartialAttach)
	}

	// Now reattach view-gc-b and verify its history is still intact.
	core2B := newMountedViewWithManager(t, mgr2, "view-gc-b", srcB)
	if _, err := core2B.ReadFile(qp(".git/HEAD")); err != nil {
		t.Fatalf("expected view-gc-b to recover after partial-attachment GC, got %v", err)
	}
	if !mgr2.Store().HasObject(headA) || !mgr2.Store().HasObject(headB) {
		t.Fatalf("expected both headA (%s) and headB (%s) to remain in store", headA, headB)
	}

	// Verify invalid/malformed lease files in <storeRoot>/leases allow store open (so startup
	// does not fail) while CollectGarbage fails closed and nextLease skips the corrupt file's ID.
	leasesDir := filepath.Join(mgr2.Store().RootDir(), "leases")
	badLeasePath := filepath.Join(leasesDir, "lease-view-999999.json")
	for _, badPayload := range []string{
		`{"format_version":1,"id":"lease-view-999999"`,
		`{"format_version":99,"id":"lease-view-999999","kind":"view","holder":"v","oids":["` + headA + `"]}`,
		`{"format_version":1,"id":"lease-view-999999","kind":"view","holder":"v","oids":["` + headA + `"],"unknown":1}`,
		`{"format_version":1,"id":"lease-view-999999","kind":"view","holder":"v","oids":["` + headA + `"]}{"extra":1}`,
		`{"format_version":1,"id":"../escape","kind":"view","holder":"v","oids":["` + headA + `"]}`,
		`{"format_version":1,"id":"lease-view-9999","kind":"view","holder":"v","oids":["` + headA + `"]}`,
		`{"format_version":1,"id":"lease-view-999999","kind":"view","holder":"v","oids":["not-a-hex-oid"]}`,
		`{"format_version":1,"id":"lease-view-999999","kind":"view","holder":"v","packs":["../evil"]}`,
	} {
		testutil.FailErr(t, "write bad lease file", os.WriteFile(badLeasePath, []byte(badPayload), 0o600))
		if _, gcErr := mgr2.Store().CollectGarbage(ctx); !errors.Is(gcErr, ErrCorruptObjectStore) {
			t.Fatalf("expected ErrCorruptObjectStore from CollectGarbage on bad lease payload %q, got %v", badPayload, gcErr)
		}
		reopened, openErr := NewRetainedObjectStore(mgr2.Store().RootDir())
		if openErr != nil {
			t.Fatalf("expected NewRetainedObjectStore to open despite bad lease payload %q, got %v", badPayload, openErr)
		}
		if _, gcErr := reopened.CollectGarbage(ctx); !errors.Is(gcErr, ErrCorruptObjectStore) {
			t.Fatalf("expected ErrCorruptObjectStore from reopened CollectGarbage on bad lease payload %q, got %v", badPayload, gcErr)
		}
		nextLeaseID, retainErr := reopened.RetainForCheckpoint("cp-after-bad-lease", []string{headA})
		testutil.FailErr(t, "retain after bad lease", retainErr)
		if nextLeaseID != "lease-checkpoint-1000000" {
			t.Fatalf("nextLeaseID = %q, want lease-checkpoint-1000000 so bad lease 999999 is never overwritten", nextLeaseID)
		}
		testutil.FailErr(t, "release next lease", reopened.ReleaseLease(nextLeaseID))
		testutil.FailErr(t, "remove bad lease file", os.Remove(badLeasePath))
	}
}

func repoRecordReleaseLeasePropagatesRemoveErrorAndPreservesRetentionAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srcDir := t.TempDir()
	gittest.Init(t, srcDir)
	testutil.FailErr(t, "write rel.txt", os.WriteFile(filepath.Join(srcDir, "rel.txt"), []byte("release-error-test-blob\n"), 0o644))
	gittest.CommitAll(t, srcDir, "initial")
	headOID := strings.TrimSpace(gittest.Run(t, srcDir, "rev-parse", "HEAD"))

	backingRoot := t.TempDir()
	mgr1 := newTestManager(t, backingRoot)
	core1 := newMountedViewWithManager(t, mgr1, "view-rel-err", srcDir)
	qp := layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/HEAD"}
	_, err := core1.ReadFile(qp)
	testutil.FailErr(t, "establish view-rel-err", err)
	waitForKeepers(t, mgr1, "view-rel-err")

	view1, err := getManagedView(mgr1, "view-rel-err")
	testutil.FailErr(t, "getManagedView", err)
	rec, ok, err := readDurableRepoRecord(mgr1, view1, "view-rel-err", ".")
	if err != nil || !ok {
		t.Fatalf("readDurableRepoRecord: ok=%v err=%v", ok, err)
	}

	// Inject a persistence failure when removing the lease file.
	mgr1.Store().mu.Lock()
	mgr1.Store().removeLeaseRecordFn = func(_ string) error {
		return errors.New("injected lease file remove failure")
	}
	mgr1.Store().mu.Unlock()

	if rErr := mgr1.Store().ReleaseLease(rec.LeaseID); rErr == nil {
		t.Fatalf("expected ReleaseLease to propagate remove error, got nil")
	}
	if vErr := mgr1.ReleaseView("view-rel-err"); vErr == nil {
		t.Fatalf("expected ReleaseView to propagate ReleaseLease error, got nil")
	}

	// Because removal failed, the lease must remain active both in memory and across store reopen.
	prunedInMem, err := mgr1.Store().CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage after failed ReleaseLease", err)
	if prunedInMem != 0 || !mgr1.Store().HasObject(headOID) {
		t.Fatalf("expected objects to remain retained after failed ReleaseLease, pruned=%d hasHead=%v", prunedInMem, mgr1.Store().HasObject(headOID))
	}

	reopenedStore, err := NewRetainedObjectStore(mgr1.Store().RootDir())
	testutil.FailErr(t, "reopen store after failed ReleaseLease", err)
	prunedReopen, err := reopenedStore.CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage on reopened store", err)
	if prunedReopen != 0 || !reopenedStore.HasObject(headOID) {
		t.Fatalf("expected objects to remain retained across restart after failed ReleaseLease, pruned=%d hasHead=%v", prunedReopen, reopenedStore.HasObject(headOID))
	}

	// Restore removal function and release cleanly; objects should now be eligible for GC.
	mgr1.Store().mu.Lock()
	mgr1.Store().removeLeaseRecordFn = nil
	mgr1.Store().mu.Unlock()
	testutil.FailErr(t, "ReleaseLease after restoring removeFn", mgr1.Store().ReleaseLease(rec.LeaseID))
	prunedAfterRelease, err := mgr1.Store().CollectGarbage(ctx)
	testutil.FailErr(t, "CollectGarbage after successful ReleaseLease", err)
	if prunedAfterRelease == 0 {
		t.Fatalf("expected objects to be pruned after successful ReleaseLease")
	}
}

func repoRecordEstablishedRepoWithMalformedOrUnreadableRefsOrIndexFailsClosed(t *testing.T) {
	t.Parallel()
	qp := func(rel string) layeredfs.QualifiedPath {
		return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
	}

	// Case 1: Malformed .git/index in established private repository fails closed and preserves evidence.
	{
		srcDir := t.TempDir()
		gittest.Init(t, srcDir)
		testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
		gittest.CommitAll(t, srcDir, "initial")

		backingRoot := t.TempDir()
		mgr1 := newTestManager(t, backingRoot)
		core1 := newMountedViewWithManager(t, mgr1, "view-corrupt-index", srcDir)
		_, err := core1.ReadFile(qp(".git/HEAD"))
		testutil.FailErr(t, "establish view-corrupt-index", err)

		view1, err := getManagedView(mgr1, "view-corrupt-index")
		testutil.FailErr(t, "getManagedView", err)
		rec, ok, err := readDurableRepoRecord(mgr1, view1, "view-corrupt-index", ".")
		if err != nil || !ok {
			t.Fatalf("readDurableRepoRecord: ok=%v err=%v", ok, err)
		}
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		idxPath := filepath.Join(rec.PrivateGitDir, "index")
		corruptIdx := []byte("DIRC-corrupt-index-payload")
		testutil.FailErr(t, "write corrupt index", os.WriteFile(idxPath, corruptIdx, 0o644))

		mgr2 := newTestManager(t, backingRoot)
		core2 := newMountedViewWithManager(t, mgr2, "view-corrupt-index", srcDir)
		if _, sErr := core2.Stat(qp(".git/HEAD")); !errors.Is(sErr, layeredfs.ErrGitPending) || !errors.Is(sErr, ErrCorruptObjectStore) {
			t.Fatalf("restart corrupt index Stat: expected ErrGitPending + ErrCorruptObjectStore, got %v", sErr)
		}
		if _, wErr := core2.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(wErr, layeredfs.ErrGitPending) || !errors.Is(wErr, ErrCorruptObjectStore) {
			t.Fatalf("restart corrupt index WriteFile: expected ErrGitPending + ErrCorruptObjectStore, got %v", wErr)
		}
		gotIdx, rErr := os.ReadFile(idxPath)
		testutil.FailErr(t, "read preserved corrupt index", rErr)
		if string(gotIdx) != string(corruptIdx) {
			t.Fatalf("expected corrupt index evidence to be preserved, got %q", string(gotIdx))
		}
	}

	// Case 2: Malformed ref file under .git/refs/heads in established private repository fails closed.
	{
		srcDir := t.TempDir()
		gittest.Init(t, srcDir)
		testutil.FailErr(t, "write p.txt", os.WriteFile(filepath.Join(srcDir, "p.txt"), []byte("v1\n"), 0o644))
		gittest.CommitAll(t, srcDir, "initial")

		backingRoot := t.TempDir()
		mgr1 := newTestManager(t, backingRoot)
		core1 := newMountedViewWithManager(t, mgr1, "view-corrupt-ref", srcDir)
		_, err := core1.ReadFile(qp(".git/HEAD"))
		testutil.FailErr(t, "establish view-corrupt-ref", err)

		view1, err := getManagedView(mgr1, "view-corrupt-ref")
		testutil.FailErr(t, "getManagedView", err)
		rec, ok, err := readDurableRepoRecord(mgr1, view1, "view-corrupt-ref", ".")
		if err != nil || !ok {
			t.Fatalf("readDurableRepoRecord: ok=%v err=%v", ok, err)
		}
		testutil.FailErr(t, "remove source .git", os.RemoveAll(filepath.Join(srcDir, ".git")))

		badRefPath := filepath.Join(rec.PrivateGitDir, "refs", "heads", "corrupt-branch")
		testutil.FailErr(t, "write corrupt ref", os.WriteFile(badRefPath, []byte("not-a-valid-oid\n"), 0o644))

		mgr2 := newTestManager(t, backingRoot)
		core2 := newMountedViewWithManager(t, mgr2, "view-corrupt-ref", srcDir)
		if _, wErr := core2.WriteFile(qp(".git/config"), []byte("[core]\n"), 0o644); !errors.Is(wErr, layeredfs.ErrGitPending) || !errors.Is(wErr, ErrCorruptObjectStore) {
			t.Fatalf("restart corrupt ref WriteFile: expected ErrGitPending + ErrCorruptObjectStore, got %v", wErr)
		}
	}
}

func TestExclusiveLeaseCreationPreservesExistingRecordWhenStartupListingFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	storeRoot := filepath.Join(t.TempDir(), "retained-store")
	_, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "open store1", err)

	oidA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	oidB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, oid := range []string{oidA, oidB} {
		objPath := filepath.Join(storeRoot, "objects", oid[:2], oid[2:])
		testutil.FailErr(t, "mkdir object dir", os.MkdirAll(filepath.Dir(objPath), 0o755))
		testutil.FailErr(t, "write loose object", os.WriteFile(objPath, []byte("obj-"+oid), 0o644))
	}
	store1, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "reopen store1 with objects", err)

	lease1, err := store1.RetainForCheckpoint("cp-existing", []string{oidA})
	testutil.FailErr(t, "retain cp-existing", err)
	leasesDir := filepath.Join(storeRoot, "leases")
	lease1Path := filepath.Join(leasesDir, lease1+".json")
	lease1Before, err := os.ReadFile(lease1Path)
	testutil.FailErr(t, "read lease1 before", err)

	// Deny listing on leasesDir (execute+write only, no read bit) so startup
	// cannot enumerate existing lease files and starts with nextLease == 0.
	testutil.FailErr(t, "chmod leasesDir 0300", os.Chmod(leasesDir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(leasesDir, 0o755) })

	store2, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "open store2 with unreadable leasesDir", err)

	// Restore directory readability after startup failed to list it. When running as root
	// chmod 0300 does not block os.ReadDir, so reset nextLease explicitly to guarantee
	// CreateExclusive collides with lease1 and must advance past it without overwriting.
	testutil.FailErr(t, "restore leasesDir 0755", os.Chmod(leasesDir, 0o755))
	store2.mu.Lock()
	store2.nextLease = 0
	store2.mu.Unlock()

	lease2, err := store2.RetainForCheckpoint("cp-new", []string{oidB})
	testutil.FailErr(t, "retain cp-new", err)
	if lease2 == lease1 {
		t.Fatalf("new lease %q collided with existing lease %q", lease2, lease1)
	}

	lease1After, err := os.ReadFile(lease1Path)
	testutil.FailErr(t, "read lease1 after", err)
	if !bytes.Equal(lease1After, lease1Before) {
		t.Fatalf("existing lease %s was modified:\nbefore: %s\nafter:  %s", lease1, lease1Before, lease1After)
	}

	store3, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "open store3 after repair", err)
	_, err = store3.CollectGarbage(ctx)
	testutil.FailErr(t, "gc after repair", err)
	if !store3.HasObject(oidA) || !store3.HasObject(oidB) {
		t.Fatalf("expected both oidA (%t) and oidB (%t) retained after repaired GC", store3.HasObject(oidA), store3.HasObject(oidB))
	}
}

func TestInterruptedLeaseStagingDoesNotBlockGCAndNextLeaseTakesNumber(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	storeRoot := filepath.Join(t.TempDir(), "retained-store")
	_, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "init store", err)

	oidKeep := "1111111111111111111111111111111111111111"
	oidUnref := "2222222222222222222222222222222222222222"
	for _, oid := range []string{oidKeep, oidUnref} {
		objPath := filepath.Join(storeRoot, "objects", oid[:2], oid[2:])
		testutil.FailErr(t, "mkdir object dir", os.MkdirAll(filepath.Dir(objPath), 0o755))
		testutil.FailErr(t, "write loose object", os.WriteFile(objPath, []byte("obj-"+oid), 0o644))
	}

	// Simulate a stop after fseffect creates a staging file for lease 1 and
	// before it is renamed into place.
	leasesDir := filepath.Join(storeRoot, "leases")
	stagedPath := filepath.Join(leasesDir, ".lease-checkpoint-000001.json.0123456789abcdef01234567.tmp")
	testutil.FailErr(t, "write interrupted staging file", os.WriteFile(stagedPath, []byte(`{"format_version":1`), 0o600))

	reopened, err := NewRetainedObjectStoreContext(ctx, storeRoot)
	testutil.FailErr(t, "reopen after interrupted staging", err)

	leaseID, err := reopened.RetainForCheckpoint("cp-fresh", []string{oidKeep})
	testutil.FailErr(t, "retain cp-fresh", err)
	if leaseID != "lease-checkpoint-000001" {
		t.Fatalf("next leaseID = %q, want lease-checkpoint-000001", leaseID)
	}

	_, err = reopened.CollectGarbage(ctx)
	testutil.FailErr(t, "gc after interrupted staging", err)
	if !reopened.HasObject(oidKeep) {
		t.Fatalf("expected retained object %s to remain after GC", oidKeep)
	}
	if reopened.HasObject(oidUnref) {
		t.Fatalf("expected unreferenced object %s to be collected", oidUnref)
	}
	if _, statErr := os.Stat(stagedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected abandoned staging file to be removed, stat err = %v", statErr)
	}
}

func TestConsolidateCheckpointLeasesMergesAllReposAndSurvivesStop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	seedLegacyMultiRepoStore := func(t *testing.T) (string, string, string, string, string, string) {
		t.Helper()
		tmp := t.TempDir()
		storeRoot := filepath.Join(tmp, "retained-store")
		initStore, err := NewRetainedObjectStoreContext(ctx, storeRoot)
		testutil.FailErr(t, "init store", err)

		buildPackedRepo := func(name, content string) (string, string) {
			dir := filepath.Join(tmp, name)
			testutil.FailErr(t, "mkdir "+name, os.MkdirAll(dir, 0o755))
			gittest.Init(t, dir)
			gittest.Run(t, dir, "checkout", "-b", "main")
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name+".txt"), []byte(content), 0o644))
			gittest.CommitAll(t, dir, "commit "+name)
			oid := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
			gittest.Run(t, dir, "repack", "-a", "-d")
			objDir := filepath.Join(dir, ".git", "objects")
			_, _, impErr := initStore.ImportRepositoryObjects(ctx, []string{objDir}, []string{oid})
			testutil.FailErr(t, "import "+name, impErr)
			entries, rErr := os.ReadDir(filepath.Join(objDir, "pack"))
			testutil.FailErr(t, "readdir pack "+name, rErr)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".pack") {
					return oid, strings.TrimSuffix(e.Name(), ".pack")
				}
			}
			t.Fatalf("no .pack found for %s", name)
			return "", ""
		}

		oidRepo1, pack1 := buildPackedRepo("repo1", "repo1-payload\n")
		oidRepo2, pack2 := buildPackedRepo("repo2", "repo2-payload\n")
		oidUnref := "cccccccccccccccccccccccccccccccccccccccc"
		objPath := filepath.Join(storeRoot, "objects", oidUnref[:2], oidUnref[2:])
		testutil.FailErr(t, "mkdir unref dir", os.MkdirAll(filepath.Dir(objPath), 0o755))
		testutil.FailErr(t, "write unref object", os.WriteFile(objPath, []byte("obj-"+oidUnref), 0o644))

		// One checkpoint has pack-only leases per repository and a third OID-only lease covering
		// both commits so dropping either pack union or OID union fails GC.
		leasesDir := filepath.Join(storeRoot, "leases")
		writeLease := func(id, body string) {
			testutil.FailErr(t, "write "+id, os.WriteFile(filepath.Join(leasesDir, id+".json"), []byte(body), 0o600))
		}
		writeLease("lease-checkpoint-000001", fmt.Sprintf(`{"format_version":1,"id":"lease-checkpoint-000001","kind":"checkpoint","holder":"cp-multi","oids":[],"packs":[%q]}`, pack1))
		writeLease("lease-checkpoint-000002", fmt.Sprintf(`{"format_version":1,"id":"lease-checkpoint-000002","kind":"checkpoint","holder":"cp-multi","oids":[],"packs":[%q]}`, pack2))
		writeLease("lease-checkpoint-000003", fmt.Sprintf(`{"format_version":1,"id":"lease-checkpoint-000003","kind":"checkpoint","holder":"cp-multi","oids":[%q,%q]}`, oidRepo1, oidRepo2))
		return storeRoot, oidRepo1, oidRepo2, pack1, pack2, oidUnref
	}

	t.Run("merges_objects_and_packs_of_all_leases_before_gc", func(t *testing.T) {
		t.Parallel()
		storeRoot, oidRepo1, oidRepo2, pack1, pack2, oidUnref := seedLegacyMultiRepoStore(t)

		store, err := NewRetainedObjectStoreContext(ctx, storeRoot)
		testutil.FailErr(t, "open store", err)
		testutil.FailErr(t, "reconcile", store.ReleaseOrphanedCheckpointLeases(func(cpID string) (bool, error) {
			return cpID == "cp-multi", nil
		}))
		if got := store.ActiveLeases(); got != 1 {
			t.Fatalf("ActiveLeases after consolidation = %d, want 1", got)
		}
		_, err = store.CollectGarbage(ctx)
		testutil.FailErr(t, "CollectGarbage", err)
		if !store.HasObject(oidRepo1) || !store.HasObject(oidRepo2) {
			t.Fatalf("expected both repo objects retained: repo1=%v repo2=%v", store.HasObject(oidRepo1), store.HasObject(oidRepo2))
		}
		if !store.HasObject("pack:"+pack1) || !store.HasObject("pack:"+pack2) {
			t.Fatalf("expected both repo packs retained: pack1=%v pack2=%v", store.HasObject("pack:"+pack1), store.HasObject("pack:"+pack2))
		}
		if store.HasObject(oidUnref) {
			t.Fatalf("expected unreferenced object %s to be collected", oidUnref)
		}
	})

	t.Run("stop_between_persisting_merged_lease_and_releasing_extras_finishes_on_reopen", func(t *testing.T) {
		t.Parallel()
		storeRoot, oidRepo1, oidRepo2, pack1, pack2, _ := seedLegacyMultiRepoStore(t)

		store1, err := NewRetainedObjectStoreContext(ctx, storeRoot)
		testutil.FailErr(t, "open store1", err)
		var removeCalls int
		store1.mu.Lock()
		store1.removeLeaseRecordFn = func(path string) error {
			removeCalls++
			if removeCalls == 1 {
				return os.Remove(path)
			}
			return errors.New("simulated stop between extra lease removals")
		}
		store1.mu.Unlock()

		if err := store1.ReleaseOrphanedCheckpointLeases(func(cpID string) (bool, error) {
			return cpID == "cp-multi", nil
		}); err == nil {
			t.Fatal("expected error when releasing second extra lease is blocked")
		}
		if removeCalls != 2 {
			t.Fatalf("expected first extra lease removed and second blocked, got %d calls", removeCalls)
		}

		// Reopen anew and run cleanup again: merged lease 1 already persisted, extras are released cleanly.
		store2, err := NewRetainedObjectStoreContext(ctx, storeRoot)
		testutil.FailErr(t, "reopen store2", err)
		testutil.FailErr(t, "reconcile on reopen", store2.ReleaseOrphanedCheckpointLeases(func(cpID string) (bool, error) {
			return cpID == "cp-multi", nil
		}))
		if got := store2.ActiveLeases(); got != 1 {
			t.Fatalf("ActiveLeases after reopen reconcile = %d, want 1", got)
		}
		_, err = store2.CollectGarbage(ctx)
		testutil.FailErr(t, "CollectGarbage after reopen", err)
		if !store2.HasObject(oidRepo1) || !store2.HasObject(oidRepo2) || !store2.HasObject("pack:"+pack1) || !store2.HasObject("pack:"+pack2) {
			t.Fatalf("expected all merged repo objects and packs retained after reopen")
		}
	})
}
