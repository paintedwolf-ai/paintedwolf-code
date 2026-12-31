package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEditorOutboxSurvivesRelocatedRestoreAndRecoveryPreimage(t *testing.T) {
	t.Parallel()
	source := t.TempDir()
	sourceDB := testdbfixture.OpenPath(t, filepath.Join(source, "store.db"))
	relative, want := backup.SeedEditorOutbox(t, source)
	// A superseded generation and an interrupted append are outside the published header.
	log := filepath.Join(source, relative)
	testutil.FailErr(t, "seed interrupted append", os.WriteFile(log, append(append([]byte(nil), want...), []byte("unfinished-public-record")...), 0600))
	testutil.FailErr(t, "seed retired generation", os.WriteFile(filepath.Join(filepath.Dir(log), "records-7.log"), []byte("retired-public-record"), 0600))
	archive, _, err := createArchive(t, t.Context(), backup.CreateOpts{ConfigDir: source, DBPath: filepath.Join(source, "store.db"), SQLDB: sourceDB, SchemaUserVersion: db.SchemaVersion, AppVersion: "test"})
	testutil.FailErr(t, "capture collaborative work", err)
	target := t.TempDir()
	targetDB := testdbfixture.OpenPath(t, filepath.Join(target, "store.db"))
	_, targetBefore := backup.SeedEditorOutboxWithUpdate(t, target, "BBB=")
	if string(targetBefore) == string(want) {
		t.Fatal("test setup must seed distinct source and target outbox bytes")
	}
	result, err := backup.Stage(t.Context(), backup.StageOpts{ConfigDir: target, DBPath: filepath.Join(target, "store.db"), SQLDB: targetDB, ArchivePath: archivePath(t, archive), SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage relocated installation", err)
	testutil.FailErr(t, "close target store", targetDB.Close())
	testutil.FailErr(t, "apply relocated installation", backup.ApplyPending(t.Context(), target))
	testutil.FailErr(t, "validate restored editor envelope", editoroutbox.Validate(t.Context(), target))
	for label, check := range map[string]struct {
		root string
		want []byte
	}{
		"restored target": {root: target, want: want},
		"recovery copy":   {root: result.RecoveryCopyPath, want: targetBefore},
	} {
		if _, err := os.Stat(filepath.Join(check.root, filepath.Dir(relative), "records-7.log")); !os.IsNotExist(err) {
			t.Fatalf("%s: retired generation entered restored work", label)
		}
		actual, err := os.ReadFile(filepath.Join(check.root, relative))
		testutil.FailErr(t, "read "+label+" editor work", err)
		if string(actual) != string(check.want) {
			t.Fatalf("%s bytes mismatch: got %q, want %q", label, actual, check.want)
		}
	}
}

func TestBackupWaitsForNativeOutboxTransactionBeforeSnapshot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	release, err := editoroutbox.Acquire(t.Context(), root)
	testutil.FailErr(t, "hold native transaction", err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	outZip := filepath.Join(t.TempDir(), "backup.zip")
	opts := backup.CreateOpts{ConfigDir: root, SQLDB: database, DBPath: filepath.Join(root, "store.db"), SchemaUserVersion: db.SchemaVersion, AppVersion: "test"}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = backup.Create(ctx, opts, outZip)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("backup while outbox locked err = %v, want context.DeadlineExceeded", err)
	}
	if _, statErr := os.Stat(outZip); !os.IsNotExist(statErr) {
		t.Fatalf("backup archive created while outbox lock was held: %v", statErr)
	}
	entries, err := os.ReadDir(root)
	testutil.FailErr(t, "read config dir", err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".backup-snapshot-") {
			t.Fatalf("SQL snapshot directory %q created before outbox lock released", entry.Name())
		}
	}
	release()
	released = true
	_, err = backup.Create(t.Context(), opts, outZip)
	testutil.FailErr(t, "backup after outbox lock release", err)
}

func TestExplicitFreshStartRetainsOldEditorWorkWithItsRecoveryDatabase(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	relative, want := backup.SeedEditorOutbox(t, root)
	result, err := backup.StageFreshStart(t.Context(), backup.FreshStartOpts{ConfigDir: root, DBPath: filepath.Join(root, "store.db"), SQLDB: database, AppVersion: "test"})
	testutil.FailErr(t, "stage explicit fresh start", err)
	testutil.FailErr(t, "close old store", database.Close())
	testutil.FailErr(t, "apply explicit fresh start", backup.ApplyPending(t.Context(), root))
	if _, err := os.Stat(filepath.Join(root, relative)); !os.IsNotExist(err) {
		t.Fatalf("old editor identity remained beside a fresh store: %v", err)
	}
	retained, err := os.ReadFile(filepath.Join(result.RecoveryCopyPath, relative))
	testutil.FailErr(t, "read old editor recovery work", err)
	if string(retained) != string(want) {
		t.Fatal("fresh-start recovery lost pending editor work")
	}
}

func TestUpgradeRecoveryCountsOutboxOnceAfterVerifiedPublication(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "store.db")
	database := testdbfixture.OpenPath(t, path)
	relative, want := backup.SeedEditorOutbox(t, root)
	plan, err := db.PlanUpgrade(t.Context(), database)
	testutil.FailErr(t, "plan recovery", err)
	var captures []backup.RecoveryCaptureUsage
	opts := backup.CreateOpts{ConfigDir: root, DBPath: path, SQLDB: database, SchemaUserVersion: db.SchemaVersion, AppVersion: "test"}
	opts.OnRecoveryCapture = func(usage backup.RecoveryCaptureUsage) {
		archive, _, err := backup.LatestUpgradeRecovery(t.Context(), root)
		testutil.FailErr(t, "verify published capture in observer", err)
		got, err := os.ReadFile(filepath.Join(archive, relative))
		testutil.FailErr(t, "read captured editor work in observer", err)
		if string(got) != string(want) {
			t.Fatal("observer preceded complete editor capture")
		}
		info, err := os.Stat(filepath.Join(archive, "store.db"))
		testutil.FailErr(t, "stat captured database", err)
		if usage.DatabaseBytes != info.Size() {
			t.Fatalf("database accounting = %d, actual = %d", usage.DatabaseBytes, info.Size())
		}
		captures = append(captures, usage)
	}
	testutil.FailErr(t, "capture pending editor work", backup.CaptureUpgradeRecovery(t.Context(), opts, plan, "next"))
	testutil.FailErr(t, "retry interrupted boot", backup.CaptureUpgradeRecovery(t.Context(), opts, plan, "next"))
	if len(captures) != 1 {
		t.Fatalf("fresh capture observers = %d, want 1", len(captures))
	}
	logInfo, err := os.Stat(filepath.Join(root, relative))
	testutil.FailErr(t, "stat live record log", err)
	headerInfo, err := os.Stat(filepath.Join(root, filepath.Dir(relative), "header.json"))
	testutil.FailErr(t, "stat live transaction header", err)
	usage := captures[0]
	if usage.CopiedFiles+usage.SharedFiles != 2 || usage.PayloadCopiedBytes+usage.PayloadSharedBytes != logInfo.Size()+headerInfo.Size() {
		t.Fatalf("outbox must count once, independently of clone support: %+v", usage)
	}
}
