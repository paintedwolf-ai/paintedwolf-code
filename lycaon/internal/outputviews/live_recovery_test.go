package outputviews

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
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
	mgr := New(database, dataDir, DefaultMaxSessionOutputBytes, nil)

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

	// Tamper with derived file and verify the next read repairs it.
	absOut := filepath.Join(outputDir, filepath.FromSlash(outRel))
	testutil.FailErr(t, "chmod tamper", os.Chmod(absOut, 0o600))
	testutil.FailErr(t, "write tamper", os.WriteFile(absOut, []byte("TAMPERED"), 0o600))
	testutil.FailErr(t, "repair tampered output", mgr.VerifyAndRepairView(ctx, sessA, outputDir, outRel))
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

// A file that cannot be verified is never left behind, and it comes back once
// its text is readable again.
func TestUnverifiableFileIsRemovedNotTrusted(t *testing.T) {
	ctx := t.Context()
	dataDir, outputDir := t.TempDir(), t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	const sessionID = "live-limit-sess"
	testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
	mgr := New(database, dataDir, DefaultMaxSessionOutputBytes, nil)
	body := bytes.Repeat([]byte("b"), 60)
	testutil.FailErr(t, "retain", mgr.RetainLiveEnded(ctx, bgprocess.LiveEndedRetention{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, Subdir: scratch.JobOutputsSubdir, HostID: "job-over", ToolName: "command", OutputDir: outputDir,
		Files: []bgprocess.LiveEndedFile{{Leaf: "output.txt", Representation: "text", Content: body, Complete: true}},
	}))
	rel := "jobs/job-over/output.txt"
	abs := filepath.Join(outputDir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir live dir", os.MkdirAll(filepath.Dir(abs), 0o700))
	testutil.FailErr(t, "tamper live file", os.WriteFile(abs, []byte("tampered"), 0o600))
	stored := tooloutput.DiskPath(project.HostDataDir(dataDir, testdbseed.DefaultProjectID), tooloutput.ToolOutputSpillRelPath(string(body)))
	testutil.FailErr(t, "hide the stored text", os.Rename(stored, stored+".away"))
	var gone *GoneOutputError
	if err := mgr.VerifyAndRepairView(ctx, sessionID, outputDir, rel); !errors.As(err, &gone) || gone.Released || !gone.Live || gone.ToolName != "command" {
		t.Fatalf("read without the stored text = %v, want lost output of a command job", err)
	}
	if _, err := os.Lstat(abs); !os.IsNotExist(err) {
		t.Fatalf("unverified file stayed: %v", err)
	}
	testutil.FailErr(t, "restore the stored text", os.Rename(stored+".away", stored))
	testutil.FailErr(t, "read again", mgr.VerifyAndRepairView(ctx, sessionID, outputDir, rel))
	restored, err := os.ReadFile(abs)
	testutil.FailErr(t, "read restored file", err)
	if !bytes.Equal(restored, body) {
		t.Fatalf("restored %d bytes, want %d", len(restored), len(body))
	}
}
