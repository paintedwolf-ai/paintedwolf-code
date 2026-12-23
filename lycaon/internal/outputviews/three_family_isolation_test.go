package outputviews_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func retainThreeLiveLeaves(
	t *testing.T,
	mgr *outputviews.Manager,
	f *outputViewFixture,
	jobHostID string,
) (outContent, netContent, statusContent []byte) {
	t.Helper()
	outContent = []byte("live screened stdout\n")
	netContent = []byte("{\"host\":\"example.org\",\"allowed\":true}\n")
	var err error
	statusContent, err = json.Marshal(bgprocess.LiveOutputStatus{
		SchemaVersion: 1,
		Kind:          "job",
		Handle:        jobHostID,
		SessionID:     f.sessionID,
		Generation:    2,
		State:         "ended",
		Running:       false,
	})
	testutil.FailErr(t, "marshal live status", err)

	err = mgr.RetainLiveEnded(t.Context(), bgprocess.LiveEndedRetention{
		SessionID: f.sessionID,
		ProjectID: f.projectID,
		Subdir:    scratch.JobOutputsSubdir,
		HostID:    jobHostID,
		ToolName:  "command",
		ToolCall:  "call-" + jobHostID,
		OutputDir: f.outputDir,
		Files: []bgprocess.LiveEndedFile{
			{Leaf: "output.txt", Representation: "text", Content: outContent, Complete: true},
			{Leaf: "network.jsonl", Representation: "text", Content: netContent, Complete: true},
			{Leaf: "status.json", Representation: "json", Content: statusContent, Complete: true},
		},
	})
	testutil.FailErr(t, "retain three live leaves", err)
	restoreAllFiles(t, mgr, f)
	return outContent, netContent, statusContent
}

func restoreAllFiles(t *testing.T, mgr *outputviews.Manager, f *outputViewFixture) {
	t.Helper()
	release, err := mgr.HoldSessionFiles(t.Context(), f.sessionID, f.outputDir)
	testutil.FailErr(t, "restore all files", err)
	release()
}

func lookupViewRow(t *testing.T, f *outputViewFixture, relPath string) (hostID, blobRelPath string) {
	t.Helper()
	err := f.sqlDB.QueryRowContext(
		t.Context(),
		`SELECT host_id, blob_rel_path FROM session_output_views WHERE session_id = ? AND rel_path = ?`,
		f.sessionID, relPath,
	).Scan(&hostID, &blobRelPath)
	testutil.FailErr(t, "lookup session_output_views row for "+relPath, err)
	return hostID, blobRelPath
}

func assertDiskFileBytes(t *testing.T, outputDir, relPath string, want []byte) {
	t.Helper()
	abs := filepath.Join(outputDir, filepath.FromSlash(relPath))
	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read intact file "+relPath, err)
	if !bytes.Equal(got, want) {
		t.Fatalf("%s content = %q, want %q", relPath, got, want)
	}
}

func assertDiskFileAbsent(t *testing.T, outputDir, relPath string) {
	t.Helper()
	abs := filepath.Join(outputDir, filepath.FromSlash(relPath))
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be absent on disk, lstat err = %v", relPath, err)
	}
}

func TestThreeFamilyOutputViewsCoexistenceAndIsolation(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)

	// 1. Publish a result view.
	resultBody := "shortened result payload\n"
	resBlob, resSHA := f.putRetainedBlob(t, resultBody)
	resView, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "result:call-1",
		ToolName:       "command",
		BlobRelPath:    resBlob,
		BlobSHA256:     resSHA,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(resultBody)),
		OriginalBytes:  int64(len(resultBody)),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	})
	testutil.FailErr(t, "publish result view", err)

	// 2. Publish a reach view.
	reachBody := "state: complete\nmatches: files=1 sites=1\npkg/a.go:12 Foo\n"
	reachBlob, reachSHA := f.putRetainedBlob(t, reachBody)
	reachView, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "reach:SOURCE_WRITE_CALLS:scope-1:primary:1",
		ToolName:       "SOURCE_WRITE_CALLS",
		BlobRelPath:    reachBlob,
		BlobSHA256:     reachSHA,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(reachBody)),
		OriginalBytes:  int64(len(reachBody)),
		Origin:         outputviews.OriginReach,
		OutputDir:      f.outputDir,
	})
	testutil.FailErr(t, "publish reach view", err)

	// 3. Retain live ended sibling views.
	liveOut, liveNet, liveStatus := retainThreeLiveLeaves(t, mgr, f, "job-three-fam")
	liveOutRel := "jobs/job-three-fam/output.txt"
	liveNetRel := "jobs/job-three-fam/network.jsonl"
	liveStatusRel := "jobs/job-three-fam/status.json"

	// All three families coexist and verify cleanly.
	assertDiskFileBytes(t, f.outputDir, resView.RelPath, []byte(resultBody))
	assertDiskFileBytes(t, f.outputDir, reachView.RelPath, []byte(reachBody))
	assertDiskFileBytes(t, f.outputDir, liveOutRel, liveOut)
	assertDiskFileBytes(t, f.outputDir, liveNetRel, liveNet)
	assertDiskFileBytes(t, f.outputDir, liveStatusRel, liveStatus)

	// Delete one file from each family and confirm that a hold restores all three.
	testutil.FailErr(t, "remove result file", os.Remove(filepath.Join(f.outputDir, filepath.FromSlash(resView.RelPath))))
	testutil.FailErr(t, "remove reach file", os.Remove(filepath.Join(f.outputDir, filepath.FromSlash(reachView.RelPath))))
	testutil.FailErr(t, "remove live file", os.Remove(filepath.Join(f.outputDir, filepath.FromSlash(liveOutRel))))
	restoreAllFiles(t, mgr, f)

	assertDiskFileBytes(t, f.outputDir, resView.RelPath, []byte(resultBody))
	assertDiskFileBytes(t, f.outputDir, reachView.RelPath, []byte(reachBody))
	assertDiskFileBytes(t, f.outputDir, liveOutRel, liveOut)

	// Cross-session isolation across all three families.
	otherDir := t.TempDir()
	if err := mgr.VerifyAndRepairView(t.Context(), "sess-other", otherDir, resView.RelPath); !errors.Is(err, outputviews.ErrOutputViewNotFound) {
		t.Fatalf("cross-session result view err = %v, want ErrOutputViewNotFound", err)
	}
	if err := mgr.VerifyAndRepairView(t.Context(), "sess-other", otherDir, reachView.RelPath); !errors.Is(err, outputviews.ErrOutputViewNotFound) {
		t.Fatalf("cross-session reach view err = %v, want ErrOutputViewNotFound", err)
	}
	testutil.FailErr(t, "cross-session live view returns nil without exposing bytes", mgr.VerifyAndRepairView(t.Context(), "sess-other", otherDir, liveOutRel))
	assertDiskFileAbsent(t, otherDir, liveOutRel)

	// Evicting reach view removes only reach file; result and live remain intact on disk.
	testutil.FailErr(t, "evict reach view", mgr.EvictView(t.Context(), f.sessionID, reachView.HostID, f.outputDir))
	assertDiskFileAbsent(t, f.outputDir, reachView.RelPath)
	assertDiskFileBytes(t, f.outputDir, resView.RelPath, []byte(resultBody))
	assertDiskFileBytes(t, f.outputDir, liveOutRel, liveOut)
	assertDiskFileBytes(t, f.outputDir, liveNetRel, liveNet)
	assertDiskFileBytes(t, f.outputDir, liveStatusRel, liveStatus)

	// Evicting result view removes only result dir; live leaves remain intact on disk.
	testutil.FailErr(t, "evict result view", mgr.EvictView(t.Context(), f.sessionID, resView.HostID, f.outputDir))
	assertDiskFileAbsent(t, f.outputDir, resView.RelPath)
	assertDiskFileBytes(t, f.outputDir, liveOutRel, liveOut)
	assertDiskFileBytes(t, f.outputDir, liveNetRel, liveNet)
	assertDiskFileBytes(t, f.outputDir, liveStatusRel, liveStatus)
}

func TestLiveSiblingLeafIsolationOnEvictTamperAndFailedPendingRecovery(t *testing.T) {
	t.Run("evict_single_leaf_preserves_siblings_on_disk", func(t *testing.T) {
		f := newFixture(t)
		mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
		_, liveNet, liveStatus := retainThreeLiveLeaves(t, mgr, f, "job-evict-1")

		outRel := "jobs/job-evict-1/output.txt"
		netRel := "jobs/job-evict-1/network.jsonl"
		statusRel := "jobs/job-evict-1/status.json"
		outHostID, _ := lookupViewRow(t, f, outRel)

		testutil.FailErr(t, "evict output.txt only", mgr.EvictView(t.Context(), f.sessionID, outHostID, f.outputDir))

		// Verify directly on disk BEFORE any rematerialization call.
		assertDiskFileAbsent(t, f.outputDir, outRel)
		assertDiskFileBytes(t, f.outputDir, netRel, liveNet)
		assertDiskFileBytes(t, f.outputDir, statusRel, liveStatus)
	})

	t.Run("tamper_repair_failure_preserves_siblings_on_disk", func(t *testing.T) {
		f := newFixture(t)
		mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
		_, liveNet, liveStatus := retainThreeLiveLeaves(t, mgr, f, "job-tamper-1")

		outRel := "jobs/job-tamper-1/output.txt"
		netRel := "jobs/job-tamper-1/network.jsonl"
		statusRel := "jobs/job-tamper-1/status.json"
		_, blobRel := lookupViewRow(t, f, outRel)

		// Tamper output.txt and remove its backing blob so repair fails and invokes removeTamperedDerived.
		absOut := filepath.Join(f.outputDir, filepath.FromSlash(outRel))
		testutil.FailErr(t, "chmod tampered output.txt", os.Chmod(absOut, 0o600))
		testutil.FailErr(t, "overwrite output.txt", os.WriteFile(absOut, []byte("TAMPERED"), 0o600))
		blobDisk := tooloutput.DiskPath(project.HostDataDir(f.dataDir, f.projectID), blobRel)
		testutil.FailErr(t, "remove backing blob for output.txt", os.Remove(blobDisk))

		err := mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, outRel)
		if !errors.Is(err, outputviews.ErrOutputViewUnavailable) {
			t.Fatalf("VerifyAndRepairView err = %v, want ErrOutputViewUnavailable", err)
		}

		// Verify directly on disk BEFORE any rematerialization call.
		assertDiskFileAbsent(t, f.outputDir, outRel)
		assertDiskFileBytes(t, f.outputDir, netRel, liveNet)
		assertDiskFileBytes(t, f.outputDir, statusRel, liveStatus)
	})

	t.Run("failed_pending_recovery_preserves_siblings_on_disk", func(t *testing.T) {
		f := newFixture(t)
		mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
		_, liveNet, liveStatus := retainThreeLiveLeaves(t, mgr, f, "job-recover-1")

		outRel := "jobs/job-recover-1/output.txt"
		netRel := "jobs/job-recover-1/network.jsonl"
		statusRel := "jobs/job-recover-1/status.json"
		outHostID, _ := lookupViewRow(t, f, outRel)

		// Mark output.txt pending and remove its row mid-recovery so RecoverPending hits affected != 1 cleanup.
		_, err := f.sqlDB.ExecContext(t.Context(), `UPDATE session_output_views SET placement = 'pending' WHERE host_id = ? AND session_id = ?`, outHostID, f.sessionID)
		testutil.FailErr(t, "mark output.txt pending", err)

		err = mgr.RecoverPending(t.Context(), func(ctx context.Context, sessionID string) (string, error) {
			if sessionID != f.sessionID {
				return "", errors.New("unexpected session")
			}
			_, delErr := f.sqlDB.ExecContext(ctx, `DELETE FROM session_output_views WHERE host_id = ? AND session_id = ?`, outHostID, f.sessionID)
			if delErr != nil {
				return "", delErr
			}
			return f.outputDir, nil
		})
		testutil.FailErr(t, "RecoverPending", err)

		// Verify directly on disk BEFORE any rematerialization call.
		assertDiskFileAbsent(t, f.outputDir, outRel)
		assertDiskFileBytes(t, f.outputDir, netRel, liveNet)
		assertDiskFileBytes(t, f.outputDir, statusRel, liveStatus)
	})

	t.Run("guarded_leaf_removal_refuses_substituted_directory", func(t *testing.T) {
		f := newFixture(t)
		mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
		_, liveNet, liveStatus := retainThreeLiveLeaves(t, mgr, f, "job-guard-1")

		outRel := "jobs/job-guard-1/output.txt"
		netRel := "jobs/job-guard-1/network.jsonl"
		statusRel := "jobs/job-guard-1/status.json"
		absOut := filepath.Join(f.outputDir, filepath.FromSlash(outRel))

		testutil.FailErr(t, "remove output.txt before dir substitution", os.Remove(absOut))
		testutil.FailErr(t, "substitute non-empty dir at output.txt", os.MkdirAll(absOut, 0o755))
		sentinel := filepath.Join(absOut, "keep.txt")
		testutil.FailErr(t, "write sentinel", os.WriteFile(sentinel, []byte("precious"), 0o644))

		leaf := scratch.LiveOutputFile{
			Subdir: scratch.JobOutputsSubdir,
			HostID: "job-guard-1",
			Leaf:   "output.txt",
		}
		if err := scratch.RemoveLiveOutputFile(f.outputDir, leaf); err == nil {
			t.Fatal("RemoveLiveOutputFile must refuse a substituted directory")
		}
		kept, err := os.ReadFile(sentinel)
		testutil.FailErr(t, "sentinel inside substituted dir must survive", err)
		if string(kept) != "precious" {
			t.Fatalf("sentinel content = %q, want precious", kept)
		}
		assertDiskFileBytes(t, f.outputDir, netRel, liveNet)
		assertDiskFileBytes(t, f.outputDir, statusRel, liveStatus)
	})
}
