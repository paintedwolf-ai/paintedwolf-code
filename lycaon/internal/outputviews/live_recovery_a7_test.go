package outputviews

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestLiveEndedRetentionRepairAndInterruptedRestartRecovery(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	outputDir := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	mgr := New(database, dataDir, DefaultMaxSessionOutputBytes)

	sessA := "live-a7-a"
	sessB := "live-a7-b"
	testdbseed.InsertSession(t, database, sessA, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, sessB, testdbseed.DefaultProjectID)

	// 1. Retain an ended job's files durably via RetainLiveEnded.
	endedOutput := []byte("final screened output\n")
	endedNet := []byte("{\"host\":\"example.com\",\"allowed\":true}\n")
	endedStatusBytes, err := json.Marshal(bgprocess.LiveOutputStatus{
		SchemaVersion: 1,
		Kind:          "job",
		Handle:        "job-ended-1",
		SessionID:     sessA,
		Generation:    3,
		State:         "ended",
		Running:       false,
	})
	testutil.FailErr(t, "marshal ended status", err)

	err = mgr.RetainLiveEnded(ctx, bgprocess.LiveEndedRetention{
		SessionID: sessA,
		ProjectID: testdbseed.DefaultProjectID,
		Subdir:    scratch.JobOutputsSubdir,
		HostID:    "job-ended-1",
		ToolName:  "command",
		ToolCall:  "call-ended-1",
		OutputDir: outputDir,
		Files: []bgprocess.LiveEndedFile{
			{Leaf: "output.txt", Representation: "text", Content: endedOutput, Complete: true},
			{Leaf: "network.jsonl", Representation: "text", Content: endedNet, Complete: true},
			{Leaf: "status.json", Representation: "json", Content: endedStatusBytes, Complete: true},
		},
	})
	testutil.FailErr(t, "RetainLiveEnded", err)

	// 2. Materialize & verify after simulated loss/tamper on restart.
	outRel := "jobs/job-ended-1/output.txt"
	testutil.FailErr(t, "repair missing ended output", mgr.VerifyAndRepairView(ctx, sessA, outputDir, outRel))
	got, err := os.ReadFile(filepath.Join(outputDir, filepath.FromSlash(outRel)))
	testutil.FailErr(t, "read repaired ended output", err)
	if !bytes.Equal(got, endedOutput) {
		t.Fatalf("repaired output = %q, want %q", got, endedOutput)
	}

	// Tamper with derived file and verify EnsureSessionViews repairs it.
	absOut := filepath.Join(outputDir, filepath.FromSlash(outRel))
	testutil.FailErr(t, "chmod tamper", os.Chmod(absOut, 0o600))
	testutil.FailErr(t, "write tamper", os.WriteFile(absOut, []byte("TAMPERED"), 0o600))
	testutil.FailErr(t, "EnsureSessionViews", mgr.EnsureSessionViews(ctx, sessA, outputDir))
	got, err = os.ReadFile(absOut)
	testutil.FailErr(t, "read re-repaired output", err)
	if !bytes.Equal(got, endedOutput) {
		t.Fatalf("re-repaired output = %q, want %q", got, endedOutput)
	}

	// Cross-session isolation: sessB cannot repair sessA's live view (returns nil without exposing sessA's bytes).
	otherDir := t.TempDir()
	testutil.FailErr(t, "cross-session verify", mgr.VerifyAndRepairView(ctx, sessB, otherDir, outRel))
	if _, statErr := os.Stat(filepath.Join(otherDir, filepath.FromSlash(outRel))); !os.IsNotExist(statErr) {
		t.Fatalf("expected cross-session dir to remain empty, stat err = %v", statErr)
	}

	// 3. Simulate an unresumable live job left behind on disk before restart.
	liveStatusBytes, err := json.Marshal(bgprocess.LiveOutputStatus{
		SchemaVersion: 1,
		Kind:          "job",
		Handle:        "job-live-crash",
		SessionID:     sessA,
		Generation:    2,
		State:         "live",
		Running:       true,
	})
	testutil.FailErr(t, "marshal live status", err)
	liveStatusFile := scratch.LiveOutputFile{
		Subdir: scratch.JobOutputsSubdir,
		HostID: "job-live-crash",
		Leaf:   "status.json",
	}
	testutil.FailErr(t, "publish live status", scratch.PublishLiveOutputFile(outputDir, liveStatusFile, bytes.NewReader(liveStatusBytes)))

	testutil.FailErr(t, "RecoverInterruptedLiveViews", mgr.RecoverInterruptedLiveViews(ctx, sessA, outputDir))

	// Interrupted live job now reports honest interruption/loss.
	recoveredRaw, err := os.ReadFile(filepath.Join(outputDir, "jobs", "job-live-crash", "status.json"))
	testutil.FailErr(t, "read recovered live status", err)
	var recovered bgprocess.LiveOutputStatus
	testutil.FailErr(t, "unmarshal recovered live status", json.Unmarshal(recoveredRaw, &recovered))
	if recovered.State != "ended" || recovered.Running || !recovered.Interrupted || recovered.TerminationReason != "interrupted_by_restart" || recovered.Generation != 3 {
		t.Fatalf("unexpected recovered live status: %+v", recovered)
	}

	// Already-ended job remains untouched.
	endedRaw, err := os.ReadFile(filepath.Join(outputDir, "jobs", "job-ended-1", "status.json"))
	testutil.FailErr(t, "read ended status", err)
	var endedAfter bgprocess.LiveOutputStatus
	testutil.FailErr(t, "unmarshal ended status", json.Unmarshal(endedRaw, &endedAfter))
	if endedAfter.Interrupted || endedAfter.Generation != 3 {
		t.Fatalf("ended job should not be marked interrupted: %+v", endedAfter)
	}
}

func TestRetainLiveEndedEnforcesQuotaAndContendsWithOrdinaryViews(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	outputDir := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	mgr := New(database, dataDir, 120)

	sessionID := "live-quota-sess"
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertSession(t, database, sessionID, projectID)

	// 1. Ordinary result view occupies 70 bytes of the 120-byte session budget.
	ordinary := bytes.Repeat([]byte("a"), 70)
	ordinarySum := sha256.Sum256(ordinary)
	hostDataDir := project.HostDataDir(dataDir, projectID)
	blobRel := tooloutput.ToolOutputSpillRelPath(string(ordinary))
	_, err := (blobstore.Store{Root: hostDataDir}).PutAt(ctx, blobRel, bytes.NewReader(ordinary), bytebound.Materialization(tooloutput.DefaultMaxSpillFileBytes))
	testutil.FailErr(t, "put ordinary blob", err)
	ordView, err := mgr.Publish(ctx, PublishRequest{
		SessionID:      sessionID,
		ProjectID:      projectID,
		OccurrenceKey:  "occ-ord-1",
		ToolName:       "command",
		ToolCallID:     "tc-ord-1",
		BlobRelPath:    blobRel,
		BlobSHA256:     hex.EncodeToString(ordinarySum[:]),
		Representation: "text",
		Complete:       true,
		RetainedBytes:  70,
		OriginalBytes:  70,
		Origin:         "command",
		OutputDir:      outputDir,
	})
	testutil.FailErr(t, "publish ordinary view", err)
	if got := mgr.SessionRetainedBytes(ctx, sessionID); got != 70 {
		t.Fatalf("SessionRetainedBytes = %d, want 70", got)
	}

	// 2. RetainLiveEnded exceeding remaining 50 bytes fails atomically with ErrQuotaExceeded.
	oversized := bytes.Repeat([]byte("b"), 60)
	err = mgr.RetainLiveEnded(ctx, bgprocess.LiveEndedRetention{
		SessionID: sessionID,
		ProjectID: projectID,
		Subdir:    scratch.JobOutputsSubdir,
		HostID:    "job-over",
		ToolName:  "command",
		ToolCall:  "tc-over",
		OutputDir: outputDir,
		Files: []bgprocess.LiveEndedFile{
			{Leaf: "output.txt", Representation: "text", Content: oversized, Complete: true},
		},
	})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("oversized RetainLiveEnded err = %v, want ErrQuotaExceeded", err)
	}
	if got := mgr.SessionRetainedBytes(ctx, sessionID); got != 70 {
		t.Fatalf("SessionRetainedBytes after rejected RetainLiveEnded = %d, want 70", got)
	}

	// 3. Evicting the ordinary view frees quota so RetainLiveEnded succeeds.
	testutil.FailErr(t, "EvictView ordinary", mgr.EvictView(ctx, sessionID, ordView.HostID, outputDir))
	if got := mgr.SessionRetainedBytes(ctx, sessionID); got != 0 {
		t.Fatalf("SessionRetainedBytes after eviction = %d, want 0", got)
	}
	err = mgr.RetainLiveEnded(ctx, bgprocess.LiveEndedRetention{
		SessionID: sessionID,
		ProjectID: projectID,
		Subdir:    scratch.JobOutputsSubdir,
		HostID:    "job-over",
		ToolName:  "command",
		ToolCall:  "tc-over",
		OutputDir: outputDir,
		Files: []bgprocess.LiveEndedFile{
			{Leaf: "output.txt", Representation: "text", Content: oversized, Complete: true},
		},
	})
	testutil.FailErr(t, "RetainLiveEnded after eviction", err)
	if got := mgr.SessionRetainedBytes(ctx, sessionID); got != 60 {
		t.Fatalf("SessionRetainedBytes after live retain = %d, want 60", got)
	}

	// 4. Failed repair admission removes tampered derived file while preserving
	// recoverable DB row and backing blob so repair succeeds once budget allows.
	tightMgr := New(database, dataDir, 30)
	relLive := "jobs/job-over/output.txt"
	absLive := filepath.Join(outputDir, filepath.FromSlash(relLive))
	testutil.FailErr(t, "mkdir live dir", os.MkdirAll(filepath.Dir(absLive), 0o700))
	testutil.FailErr(t, "tamper live file", os.WriteFile(absLive, []byte("tampered"), 0o600))
	if err := tightMgr.VerifyAndRepairView(ctx, sessionID, outputDir, relLive); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("tight quota repair err = %v, want ErrQuotaExceeded", err)
	}
	if _, statErr := os.Lstat(absLive); !os.IsNotExist(statErr) {
		t.Fatalf("tampered derived file must be removed on failed repair admission: %v", statErr)
	}
	testutil.FailErr(t, "repair after quota restored", mgr.VerifyAndRepairView(ctx, sessionID, outputDir, relLive))
	restored, err := os.ReadFile(absLive)
	testutil.FailErr(t, "read restored live file", err)
	if !bytes.Equal(restored, oversized) {
		t.Fatalf("restored live file mismatch: got %d bytes, want %d", len(restored), len(oversized))
	}
}
