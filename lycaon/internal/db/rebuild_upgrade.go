package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func beginRebuild(path string) (rebuildJournal, error) {
	var record rebuildJournal
	if _, err := os.Lstat(rebuildMarker(path)); !os.IsNotExist(err) { // #nosec G703
		return record, fmt.Errorf("store upgrade journal must be resolved before rebuilding")
	}
	work, err := os.MkdirTemp(filepath.Dir(path), StoreUpgradeDirectoryPrefix)
	if err != nil {
		return record, err
	}
	if err := probeRebuildExchange(filepath.Dir(path), work, fseffect.ExchangeGuarded); err != nil {
		return record, errors.Join(fmt.Errorf("store volume cannot atomically publish an upgraded database: %w", err), os.Remove(work)) // #nosec G703
	}
	identity, err := fspath.EntryIdentity(work)
	if err != nil {
		return record, errors.Join(err, os.Remove(work)) // #nosec G703
	}
	record = rebuildJournal{Version: 1, Database: filepath.Base(path), Directory: filepath.Base(work), DirectoryIdentity: identity, State: "building"}
	if err := writeRebuildJournal(path, record); err != nil {
		return record, errors.Join(err, discardRebuild(path, record))
	}
	return record, nil
}

func upgradeRetained(ctx context.Context, path string, source *sql.DB, plan migrations.Plan, hooks UpgradeHooks, staged bool, registry *migrations.Registry) (err error) {
	if !staged && hooks.Before == nil {
		return fmt.Errorf("schema upgrade requires installation recovery capture")
	}
	plan, err = plan.PrepareRetainedStorage(ctx, source)
	if err != nil {
		return err
	}
	record, err := beginRebuild(path)
	if err != nil {
		return err
	}
	defer func() {
		if record.State == "building" {
			err = errors.Join(err, discardRebuild(path, record))
		}
	}()
	// Fold the existing WAL before copying so source reads do not resolve every
	// page through it. SQLite's checkpoint preserves the original logical store.
	if err := checkpointRebuildSource(ctx, path); err != nil {
		return err
	}
	if err := source.Close(); err != nil {
		return err
	}
	if err := sealRebuiltStore(ctx, path); err != nil {
		return err
	}
	work := filepath.Join(filepath.Dir(path), record.Directory)
	replacement := filepath.Join(work, "replacement.db")
	if hooks.Progress != nil {
		hooks.Progress(migrations.Migrating)
	}
	prepared, err := copyRetainedStore(ctx, path, replacement, plan, hooks.Progress)
	if err != nil {
		return err
	}
	// Recovery capture verifies the sealed released-shape image and complete
	// installation payload. Whole-file copies retain source bytes directly;
	// reconstructed images receive structural validation before capture.
	if err := captureRetainedRecovery(ctx, replacement, plan, hooks, staged, prepared); err != nil {
		return err
	}
	if err := executeRetainedRoute(ctx, replacement, plan, hooks.Progress, registry, staged, prepared.sharedOriginal); err != nil {
		return err
	}
	if err := sealRebuiltStore(ctx, replacement); err != nil {
		return err
	}
	if err := prepareRebuildPublication(path, replacement, &record); err != nil {
		return err
	}
	// Exchange publishes the commit atomically. Filesystem failures preserve the
	// journal and both files so restart can determine whether it committed.
	if err := finishRebuildPublication(path, record, nil); err != nil {
		return err
	}
	if staged {
		return CompleteStoreUpgrade(path)
	}
	return nil
}

func captureRetainedRecovery(ctx context.Context, replacement string, plan migrations.Plan, hooks UpgradeHooks, staged bool, prepared retainedCopyResult) (err error) {
	reader, err := OpenReadOnly(ctx, replacement)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	if hooks.Progress != nil {
		hooks.Progress(migrations.Validating)
	}
	if prepared.preparedIdentity != "" {
		if err := requireRebuildIdentity(replacement, prepared.preparedIdentity); err != nil {
			return err
		}
	} else if err := validateUpgradeStructure(ctx, reader); err != nil {
		return err
	}
	if staged {
		return nil
	}
	if hooks.Progress != nil {
		hooks.Progress(migrations.Snapshotting)
	}
	return hooks.Before(ctx, UpgradeSource{DB: reader, SharedOriginal: prepared.sharedOriginal}, plan)
}

const (
	// rebuildMaintenanceDSNQuery configures busy_timeout(10000) to match normal
	// store connections so transient locks (e.g. during post-upgrade restart) do
	// not immediately fail journal sealing with SQLITE_BUSY.
	rebuildMaintenanceDSNQuery = "_pragma=busy_timeout(10000)&_pragma=synchronous(full)"
	// rebuildCheckpointDSNQuery disables SQLite's internal busy sleep so
	// checkpointRebuildSource retries structured WALCheckpoint.Busy results
	// through the shared rebuildBusyPolicy loop.
	rebuildCheckpointDSNQuery = "_pragma=busy_timeout(0)&_pragma=synchronous(full)"
	sealBusyInitialDelay      = 10 * time.Millisecond
	sealBusyMaxDelay          = 100 * time.Millisecond
	sealBusyTimeout           = 10 * time.Second
)

type rebuildBusyPolicyKey struct{}

type rebuildBusyPolicy struct {
	timeout      time.Duration
	initialDelay time.Duration
	maxDelay     time.Duration
	now          func() time.Time
	wait         func(context.Context, time.Duration) error
	onBusy       func(operation string)
	sealStep     func(context.Context, *sql.DB) (string, error)
	checkpoint   func(context.Context, DBTX, WALCheckpointMode) (WALCheckpoint, error)
}

func defaultRebuildBusyPolicy() rebuildBusyPolicy {
	return rebuildBusyPolicy{
		timeout:      sealBusyTimeout,
		initialDelay: sealBusyInitialDelay,
		maxDelay:     sealBusyMaxDelay,
		now:          time.Now,
		wait:         waitSealBusyDelay,
		sealStep: func(ctx context.Context, database *sql.DB) (string, error) {
			var mode string
			err := database.QueryRowContext(ctx, `PRAGMA journal_mode=DELETE`).Scan(&mode)
			return mode, err
		},
		checkpoint: checkpointDatabase,
	}
}

func withRebuildBusyPolicy(ctx context.Context, policy rebuildBusyPolicy) context.Context {
	return context.WithValue(ctx, rebuildBusyPolicyKey{}, policy)
}

func rebuildBusyPolicyFromContext(ctx context.Context) rebuildBusyPolicy {
	base := defaultRebuildBusyPolicy()
	if ctx == nil {
		return base
	}
	override, ok := ctx.Value(rebuildBusyPolicyKey{}).(rebuildBusyPolicy)
	if !ok {
		return base
	}
	if override.timeout > 0 {
		base.timeout = override.timeout
	}
	if override.initialDelay > 0 {
		base.initialDelay = override.initialDelay
	}
	if override.maxDelay > 0 {
		base.maxDelay = override.maxDelay
	}
	if override.now != nil {
		base.now = override.now
	}
	if override.wait != nil {
		base.wait = override.wait
	}
	if override.onBusy != nil {
		base.onBusy = override.onBusy
	}
	if override.sealStep != nil {
		base.sealStep = override.sealStep
	}
	if override.checkpoint != nil {
		base.checkpoint = override.checkpoint
	}
	return base
}

func waitSealBusyDelay(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func isSQLiteBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
}

func sealRebuiltStore(ctx context.Context, path string) error {
	policy := rebuildBusyPolicyFromContext(ctx)
	deadline := policy.now().Add(policy.timeout)
	delay := policy.initialDelay
	for {
		database, err := openCounted(fileDSN(path, rebuildMaintenanceDSNQuery), nil)
		if err != nil {
			return err
		}
		mode, err := policy.sealStep(ctx, database)
		err = errors.Join(err, database.Close())
		if err == nil {
			if mode != "delete" {
				return fmt.Errorf("rebuilt store still requires a journal")
			}
			return syncSealedStore(path, fssync.File)
		}
		// SQLite's PRAGMA journal_mode=DELETE returns SQLITE_BUSY immediately
		// without invoking busy_timeout while another handle holds a WAL/SHM lock.
		if !isSQLiteBusy(err) {
			return err
		}
		if policy.onBusy != nil {
			policy.onBusy("seal")
		}
		remaining := deadline.Sub(policy.now())
		if remaining <= 0 {
			return err
		}
		if waitErr := policy.wait(ctx, min(delay, remaining)); waitErr != nil {
			return waitErr
		}
		delay = min(delay*2, policy.maxDelay)
	}
}

func syncSealedStore(path string, syncFile func(*os.File) error) error {
	for _, name := range []string{path, filepath.Dir(path)} {
		file, err := os.Open(name) // #nosec G304,G703
		if err != nil {
			return err
		}
		if err := errors.Join(syncFile(file), file.Close()); err != nil {
			return err
		}
	}
	return nil
}

func prepareRebuildPublication(path, replacement string, record *rebuildJournal) error {
	if err := requireSealedRebuild(path); err != nil {
		return err
	}
	if err := requireSealedRebuild(replacement); err != nil {
		return err
	}
	identity, err := fspath.EntryIdentity(path)
	if err != nil {
		return err
	}
	record.OriginalIdentity = identity
	identity, err = fspath.EntryIdentity(replacement)
	if err != nil {
		return err
	}
	record.ReplacementIdentity = identity
	record.State = "prepared"
	return writeRebuildJournal(path, *record)
}

// Keep the inspected reader open until checkpoint completes, retaining its WAL
// index instead of recovering the large log again on a fresh connection.
func checkpointRebuildSource(ctx context.Context, path string) (err error) {
	policy := rebuildBusyPolicyFromContext(ctx)
	deadline := policy.now().Add(policy.timeout)
	delay := policy.initialDelay
	writer, err := openCounted(fileDSN(path, rebuildCheckpointDSNQuery), nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, writer.Close()) }()
	for {
		result, err := policy.checkpoint(ctx, writer, WALCheckpointTruncate)
		if err == nil && result.Complete() {
			return nil
		}
		busy := (err == nil && result.Busy) || isSQLiteBusy(err)
		if !busy {
			if err != nil {
				return err
			}
			return fmt.Errorf("source checkpoint still has active readers")
		}
		if policy.onBusy != nil {
			policy.onBusy("checkpoint")
		}
		remaining := deadline.Sub(policy.now())
		if remaining <= 0 {
			if err != nil {
				return err
			}
			return fmt.Errorf("source checkpoint still has active readers")
		}
		if waitErr := policy.wait(ctx, min(delay, remaining)); waitErr != nil {
			return waitErr
		}
		delay = min(delay*2, policy.maxDelay)
	}
}

// Exercise the same cross-directory exchange as publication, before touching
// SQLite. These empty, exclusively created entries contain no user data.
func probeRebuildExchange(root, work string, exchange func(string, string, string, string, string) error) (err error) {
	first, err := os.CreateTemp(root, ".store-exchange-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(first.Name())) }() // #nosec G703
	if err := first.Close(); err != nil {
		return err
	}
	second, err := os.CreateTemp(work, ".store-exchange-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(second.Name())) }() // #nosec G703
	if err := second.Close(); err != nil {
		return err
	}
	firstIdentity, err := fspath.EntryIdentity(first.Name())
	if err != nil {
		return err
	}
	secondIdentity, err := fspath.EntryIdentity(second.Name())
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, second.Name())
	if err != nil {
		return err
	}
	err = exchange(root, filepath.Base(first.Name()), relative, firstIdentity, secondIdentity)
	// Some volumes report unsupported exchange flags as EINVAL. Both paths
	// and identities above were created here, so retain the cause and classify
	// this specific operation as unsupported without reclassifying other EINVALs.
	if errors.Is(err, syscall.EINVAL) {
		return errors.Join(fseffect.ErrUnsupported, err)
	}
	return err
}
