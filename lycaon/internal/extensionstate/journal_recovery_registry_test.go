package extensionstate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStartupRecoveryRegistryContinuesAfterExtensionConflict(t *testing.T) {
	ctx := t.Context()
	sqlDB := journalDB(t)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO projects(id, name, last_opened_at, created_at) VALUES('proj-2','P2','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed proj-2", err)

	j := NewSQLJournal(sqlDB)
	var noticed []RecoveryConflictNotice
	j.OnConflict = func(_ context.Context, n RecoveryConflictNotice) {
		noticed = append(noticed, n)
	}

	// Conflict 1: desired file modified in proj-1.
	dir1 := t.TempDir()
	desired1 := filepath.Join(dir1, "extensions.yaml")
	lock1 := filepath.Join(dir1, "extensions.lock.yaml")
	editedDesired := []byte("desired: user-edit-1\n")
	stagedLock1 := []byte("lock: staged-1\n")
	testutil.FailErr(t, "write edited desired1", os.WriteFile(desired1, editedDesired, 0o600))
	testutil.FailErr(t, "write staged lock1", os.WriteFile(lock1, stagedLock1, 0o600))
	id1, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir1,
		DesiredPath: desired1,
		LockPath:    lock1,
		PrevDesired: []byte("desired: old-1\n"),
		NextDesired: []byte("desired: staged-1\n"),
		PrevLock:    []byte("lock: old-1\n"),
		NextLock:    stagedLock1,
	})
	testutil.FailErr(t, "begin 1", err)

	// Conflict 2 in the SAME recovery pass: lock file modified in proj-2.
	dir2 := t.TempDir()
	desired2 := filepath.Join(dir2, "extensions.yaml")
	lock2 := filepath.Join(dir2, "extensions.lock.yaml")
	stagedDesired2 := []byte("desired: staged-2\n")
	editedLock2 := []byte("lock: user-edit-2\n")
	testutil.FailErr(t, "write staged desired2", os.WriteFile(desired2, stagedDesired2, 0o600))
	testutil.FailErr(t, "write edited lock2", os.WriteFile(lock2, editedLock2, 0o600))
	id2, err := j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-2",
		ProjectDir:  dir2,
		DesiredPath: desired2,
		LockPath:    lock2,
		PrevDesired: []byte("desired: old-2\n"),
		NextDesired: stagedDesired2,
		PrevLock:    []byte("lock: old-2\n"),
		NextLock:    []byte("lock: staged-2\n"),
	})
	testutil.FailErr(t, "begin 2", err)

	registry := bootrecovery.New()
	testutil.FailErr(t, "register extension-operations", registry.Register(bootrecovery.Entry{
		Name:  "extension-operations",
		Kind:  bootrecovery.KindJournal,
		Phase: bootrecovery.PhaseBuild,
		Run: func(ctx context.Context) error {
			return j.Recover(ctx, nil, nil)
		},
	}))

	report, err := registry.Run(ctx, bootrecovery.PhaseBuild)
	if err != nil || report.Err() != nil || len(report.Degraded()) != 0 {
		t.Fatalf("bootrecovery.Registry failed on settled extension conflicts: report=%+v err=%v", report, err)
	}
	if journalPresent(t, sqlDB, id1) || journalPresent(t, sqlDB, id2) {
		t.Fatal("settled conflict rows remained pending in extension_operations")
	}
	if len(noticed) != 2 || noticed[0].Path != desired1 || noticed[1].Path != lock2 {
		t.Fatalf("OnConflict notices = %+v, want [%s, %s]", noticed, desired1, lock2)
	}
	got1, readErr := os.ReadFile(desired1)
	testutil.FailErr(t, "read desired1", readErr)
	if string(got1) != string(editedDesired) {
		t.Fatalf("desired1 overwritten: got %q, want %q", got1, editedDesired)
	}
	got2, readErr := os.ReadFile(lock2)
	testutil.FailErr(t, "read lock2", readErr)
	if string(got2) != string(editedLock2) {
		t.Fatalf("lock2 overwritten: got %q, want %q", got2, editedLock2)
	}

	// Operational read failure (desiredPath is a directory) MUST still block startup recovery.
	dir3 := t.TempDir()
	unreadableDesired := filepath.Join(dir3, "extensions.yaml")
	testutil.FailErr(t, "mkdir unreadable desired", os.MkdirAll(unreadableDesired, 0o700))
	_, err = j.Begin(ctx, Operation{
		Scope:       api.ExtensionsScopeProject,
		ProjectID:   "proj-1",
		ProjectDir:  dir3,
		DesiredPath: unreadableDesired,
		LockPath:    filepath.Join(dir3, "extensions.lock.yaml"),
		PrevDesired: []byte("old\n"),
		NextDesired: []byte("next\n"),
		PrevLock:    []byte("old\n"),
		NextLock:    []byte("next\n"),
	})
	testutil.FailErr(t, "begin unreadable", err)

	registryFail := bootrecovery.New()
	testutil.FailErr(t, "register failing extension-operations", registryFail.Register(bootrecovery.Entry{
		Name:  "extension-operations",
		Kind:  bootrecovery.KindJournal,
		Phase: bootrecovery.PhaseBuild,
		Run: func(ctx context.Context) error {
			return j.Recover(ctx, nil, nil)
		},
	}))
	if failReport, failErr := registryFail.Run(ctx, bootrecovery.PhaseBuild); failErr == nil && failReport.Err() == nil {
		t.Fatalf("expected bootrecovery.Registry to report unsettled failure on unreadable state file, got report=%+v err=%v", failReport, failErr)
	}
}
