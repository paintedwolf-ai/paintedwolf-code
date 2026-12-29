package backup_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func seedLargePackedCheckpointRepo(t *testing.T, fileCount int) (repoDir, commitOID, packBase string) {
	t.Helper()
	repoDir = t.TempDir()
	gittest.Run(t, repoDir, "init", "--bare", "-q")

	var stream bytes.Buffer
	stream.WriteString("commit refs/heads/main\n")
	stream.WriteString("mark :1\n")
	stream.WriteString("committer Test User <test@example.com> 1700000000 +0000\n")
	stream.WriteString("data 18\nlarge checkpoint\n\n")
	for i := range fileCount {
		body := fmt.Sprintf("blob-%05d\n", i)
		fmt.Fprintf(&stream, "M 100644 inline f/%05d\ndata %d\n%s\n", i, len(body), body)
	}
	stream.WriteString("done\n")

	out, code, err := gitexec.Run(t.Context(), repoDir, []string{"fast-import", "--quiet"}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Input:   stream.Bytes(),
	})
	if err != nil || code != 0 {
		t.Fatalf("git fast-import failed (code %d, err %v): %s", code, err, strings.TrimSpace(string(out)))
	}

	commitOID = strings.TrimSpace(gittest.Run(t, repoDir, "rev-parse", "refs/heads/main"))
	gittest.Run(t, repoDir, "repack", "-a", "-d")
	gittest.Run(t, repoDir, "prune-packed")
	packBase = findSinglePackBase(t, filepath.Join(repoDir, "objects", "pack"))

	// Confirm the repository's object list genuinely exceeds the 1 MiB buffered output cap.
	var listBuf bytes.Buffer
	diag, code, err := gitexec.RunTo(t.Context(), repoDir, []string{"rev-list", "--objects", commitOID}, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
	}, &listBuf)
	if err != nil || code != 0 {
		t.Fatalf("git rev-list --objects failed (code %d, err %v): %s", code, err, strings.TrimSpace(string(diag)))
	}
	if listBuf.Len() <= exec.DefaultMaxOutputBytes {
		t.Fatalf("fixture rev-list --objects size = %d bytes, want > %d", listBuf.Len(), exec.DefaultMaxOutputBytes)
	}
	return repoDir, commitOID, packBase
}

func TestBackupLargeWorkerCheckpointStreamsObjectLists(t *testing.T) {
	t.Parallel()
	const fileCount = 24000
	fx := setupCheckpointBackupFixture(t)
	retainedObjectsDir := filepath.Join(fx.root, "worker-branches", ".adapter", "privategit", "retained-store", "objects")
	testutil.FailErr(t, "clear default objects", os.RemoveAll(retainedObjectsDir))

	repoDir, commitOID, packBase := seedLargePackedCheckpointRepo(t, fileCount)
	copyGitObjectsDir(t, filepath.Join(repoDir, "objects"), retainedObjectsDir)

	writeCheckpointManifestAndMeta(t, fx, checkpoint.PrivateGitSnapshot{
		HeadRef:         "refs/heads/main",
		Refs:            map[string]string{"refs/heads/main": commitOID},
		RetainedObjects: []string{commitOID, "pack:" + packBase},
	})

	opts := backup.CreateOpts{
		ConfigDir:         fx.root,
		DBPath:            filepath.Join(fx.root, "store.db"),
		SQLDB:             fx.database,
		AppVersion:        "1.0.0",
		SchemaUserVersion: db.SchemaVersion,
	}

	if err := backup.ValidateLiveReferences(t.Context(), fx.database, fx.root); err != nil {
		t.Errorf("ValidateLiveReferences failed on large checkpoint: %v", err)
	}

	plan, err := db.PlanUpgrade(t.Context(), fx.database)
	testutil.FailErr(t, "plan upgrade", err)
	if err := backup.CaptureUpgradeRecovery(t.Context(), opts, plan, "1.0.1"); err != nil {
		t.Errorf("CaptureUpgradeRecovery failed on large checkpoint: %v", err)
	}

	archivePath := filepath.Join(t.TempDir(), "large-checkpoint.zip")
	if _, err := backup.Create(t.Context(), opts, archivePath); err != nil {
		t.Errorf("Create failed on large checkpoint: %v", err)
		return
	}

	restoredRoot := t.TempDir()
	if _, err := backup.Stage(t.Context(), backup.StageOpts{
		ConfigDir:     restoredRoot,
		ArchivePath:   archivePath,
		SchemaVersion: db.SchemaVersion,
	}); err != nil {
		t.Errorf("Stage failed on large checkpoint: %v", err)
		return
	}
	testutil.FailErr(t, "apply large checkpoint archive", backup.ApplyPending(t.Context(), restoredRoot))

	verifyRepo := t.TempDir()
	gittest.Run(t, verifyRepo, "init", "--bare", "-q")
	copyGitObjectsDir(t, filepath.Join(restoredRoot, "worker-branches", ".adapter", "privategit", "retained-store", "objects"), filepath.Join(verifyRepo, "objects"))
	gittest.Run(t, verifyRepo, "fsck", "--full", "--strict")
	got := gittest.Run(t, verifyRepo, "cat-file", "-p", commitOID+":f/23999")
	if got != "blob-23999\n" {
		t.Fatalf("restored blob content = %q, want %q", got, "blob-23999\n")
	}
}
