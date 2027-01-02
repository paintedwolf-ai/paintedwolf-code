// Package db opens the SQLite store and applies its schema.
package db

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
)

//go:embed schema.sql
var schemaFS embed.FS

const (
	defaultDBFileMode = 0o600
	writerOpenConns   = 1
	readerOpenConns   = 8
	// Commit acknowledgement covers the WAL sync, including editor receipts.
	writerDSNQuery = "_txlock=immediate&_pragma=secure_delete(on)&_pragma=foreign_keys(on)&_pragma=busy_timeout(10000)&_pragma=synchronous(full)"
	readerDSNQuery = "mode=ro&_pragma=query_only(on)&_pragma=foreign_keys(on)&_pragma=ignore_check_constraints(off)&_pragma=busy_timeout(10000)"
)

// runningAppVersion is stamped into store_meta on Open.
var runningAppVersion = "dev"

// SetRunningAppVersion sets the version stamped by Open.
func SetRunningAppVersion(v string) {
	if v == "" {
		v = "dev"
	}
	runningAppVersion = v
}

// DefaultPath returns the default SQLite path under UserConfigDir (store.db).
func DefaultPath() (string, error) {
	dir, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "store.db"), nil
}

// StoreOptions configures non-default store connection behavior.
type StoreOptions struct {
	// FastTestSync trades writer durability on power loss for test speed.
	FastTestSync bool
	// CommitObserver sees each write transaction on the writer as it commits.
	CommitObserver CommitObserver
	// WatchRevisions configures transactional revision-row and wake-work recording.
	WatchRevisions *WatchRevisionConfig
}

// Open prepares the schema and returns a pooled handle.
func Open(dbPath string) (*Store, error) {
	return OpenWithOptions(context.Background(), dbPath, UpgradeHooks{}, StoreOptions{})
}

// OpenWithOptions opens a store after recognized upgrades and verified installation recovery capture.
// The caller holds the installation lease throughout recovery, upgrading, and serving.
func OpenWithOptions(ctx context.Context, dbPath string, hooks UpgradeHooks, opts StoreOptions) (*Store, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil { // #nosec G703 -- local SQLite store dir
		return nil, fmt.Errorf("create db directory: %w", err)
	}
	if err := ResumeStoreUpgrade(dbPath); err != nil {
		return nil, err
	}

	if err := CheckStoreHealth(dbPath); err != nil {
		return nil, err
	}

	created := false
	if info, err := os.Stat(dbPath); err != nil { // #nosec G703 -- local SQLite store path
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect database: %w", err)
		}
		if storeSidecarRemains(dbPath) {
			return nil, storeIncompatible(RecoveryReasonIntegrityFailed, 0, "store file is missing beside its journal")
		}
		created = true
	} else if info.Size() == 0 {
		if emptyStoreHasRecoveryArtifacts(dbPath) {
			return nil, storeIncompatible(RecoveryReasonIntegrityFailed, 0, "store file is empty")
		}
		created = true
	}

	if !created {
		if err := upgradeExisting(ctx, dbPath, hooks, false); err != nil {
			return nil, ClassifyStoreFailure(err)
		}
	}

	// Prepare and tighten store files ONLY before any SQLite connection is open
	// in this process, so fd open/close never drops POSIX fcntl advisory locks.
	if err := preparePrivateStoreFiles(dbPath); err != nil {
		return nil, ClassifyStoreFailure(err)
	}

	writer, err := openWriter(ctx, dbPath, opts)
	if err != nil {
		return nil, ClassifyStoreFailure(err)
	}

	if created {
		if err := prepareStoreSchema(ctx, writer, true); err != nil {
			_ = writer.Close()
			return nil, ClassifyStoreFailure(err)
		}
	}

	auditDue := false
	if !created {
		auditDue, err = integrityAuditNeeded(ctx, writer)
		if err != nil {
			_ = writer.Close()
			return nil, fmt.Errorf("read integrity audit obligation: %w", err)
		}
		if err := prepareAuditState(ctx, writer, auditDue); err != nil {
			_ = writer.Close()
			return nil, ClassifyStoreFailure(err)
		}
	}
	if err := markShutdownState(ctx, writer, false); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("mark store open: %w", err)
	}
	if err := recordAppVersion(ctx, writer, created); err != nil {
		_ = writer.Close()
		return nil, ClassifyStoreFailure(err)
	}
	if err := initializeHomeStartStoreID(ctx, writer); err != nil {
		_ = writer.Close()
		return nil, ClassifyStoreFailure(fmt.Errorf("initialize Home start store identity: %w", err))
	}

	if err := repairLegacyNoticeSearch(ctx, writer); err != nil {
		_ = writer.Close()
		return nil, ClassifyStoreFailure(fmt.Errorf("repair historical notice search: %w", err))
	}

	// Metadata-only (os.Lstat) check while writer is live; opens zero fds.
	if err := verifyPrivateStoreFiles(dbPath); err != nil {
		_ = writer.Close()
		return nil, ClassifyStoreFailure(err)
	}

	reader, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		_ = writer.Close()
		return nil, ClassifyStoreFailure(err)
	}
	store := newStore(writer, reader)
	if err := bindStoreHealth(store, dbPath); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, ClassifyStoreFailure(err)
	}
	if filepath.IsAbs(dbPath) {
		store.dataDir = filepath.Dir(dbPath)
	}
	store.integrityAuditDue = auditDue
	return store, nil
}

// UpgradeRecoveryDirName is the directory beside a store that holds the
// pre-upgrade recovery snapshots of that store.
const UpgradeRecoveryDirName = "upgrade-recovery"

// Recovery artifacts make a zero-byte store ambiguous.
func emptyStoreHasRecoveryArtifacts(dbPath string) bool {
	if storeSidecarRemains(dbPath) {
		return true
	}
	_, err := os.Stat(filepath.Join(filepath.Dir(dbPath), UpgradeRecoveryDirName)) // #nosec G703
	return err == nil || !os.IsNotExist(err)
}

// storeSidecarRemains reports whether any SQLite sidecar remains beside dbPath.
func storeSidecarRemains(dbPath string) bool {
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if _, err := os.Stat(dbPath + suffix); err == nil || !os.IsNotExist(err) { // #nosec G703 -- local SQLite store path
			return true
		}
	}
	return false
}

// OpenReadOnly opens an existing store without schema preparation or write access.
func OpenReadOnly(ctx context.Context, dbPath string) (*sql.DB, error) {
	dsn := fileDSN(dbPath, readerDSNQuery)
	sqlDB, err := openCounted(dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("open read-only database: %w", err)
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping read-only database: %w", err)
	}
	sqlDB.SetMaxOpenConns(readerOpenConns)
	sqlDB.SetMaxIdleConns(readerOpenConns)
	return sqlDB, nil
}

// ClassifyStoreFailure preserves the distinction between damaged bytes and
// an operation that cannot currently access or write them.
func ClassifyStoreFailure(err error) error {
	if err == nil || errors.Is(err, ErrStoreIncompatible) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var space *InsufficientSpaceError
	if errors.As(err, &space) {
		return &StoreIncompatibleError{Reason: RecoveryReasonInsufficientSpace, Detail: space.Error(), Space: space, Cause: err}
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return storeIncompatibleWithCause(RecoveryReasonIntegrityFailed, 0, err)
		case sqlite3.SQLITE_FULL:
			return storeIncompatibleWithCause(RecoveryReasonInsufficientSpace, 0, err)
		case sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_IOERR, sqlite3.SQLITE_PERM, sqlite3.SQLITE_READONLY:
			return storeIncompatibleWithCause(RecoveryReasonStorageUnavailable, 0, err)
		}
	}
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return storeIncompatibleWithCause(RecoveryReasonInsufficientSpace, 0, err)
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, fseffect.ErrUnsupported) {
		return storeIncompatibleWithCause(RecoveryReasonStorageUnavailable, 0, err)
	}
	return err
}

// Immediate transactions acquire the write lock before reads.
func openWriter(ctx context.Context, dbPath string, opts StoreOptions) (*sql.DB, error) {
	query := writerDSNQuery
	if opts.FastTestSync {
		query = "_txlock=immediate&_pragma=secure_delete(on)&_pragma=foreign_keys(on)&_pragma=busy_timeout(10000)&_pragma=synchronous(normal)&_pragma=temp_store(memory)&_pragma=cache_size(-2000)"
	}
	dsn := fileDSN(dbPath, query)
	sqlDB, err := openCountedWithRevisions(dsn, opts.CommitObserver, opts.WatchRevisions)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	maintCtx := withConnectionMaintenance(ctx)
	if _, err := sqlDB.ExecContext(maintCtx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("configure incremental auto-vacuum: %w", err)
	}
	if _, err := sqlDB.ExecContext(maintCtx, `PRAGMA journal_mode=WAL`); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("configure wal journal: %w", err)
	}
	// A WAL that grew while a reader pinned it shrinks back to this size the
	// next time a write restarts it after a complete checkpoint.
	if _, err := sqlDB.ExecContext(maintCtx, fmt.Sprintf(`PRAGMA journal_size_limit=%d`, walSizeLimitBytes)); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("configure wal size limit: %w", err)
	}
	sqlDB.SetMaxOpenConns(writerOpenConns)
	sqlDB.SetMaxIdleConns(writerOpenConns)
	return sqlDB, nil
}

func fileDSN(dbPath, query string) string {
	path := url.URL{Path: filepath.ToSlash(dbPath)}
	return "file:" + path.EscapedPath() + "?" + query
}

func recordAppVersion(ctx context.Context, sqlDB Handle, created bool) error {
	current := runningAppVersion
	if created {
		return RecordAppVersionTransition(ctx, sqlDB, current, "", false)
	}
	previous, ok, err := ReadAppVersion(ctx, sqlDB)
	if err != nil {
		return err
	}
	if !ok {
		return RecordAppVersionTransition(ctx, sqlDB, current, "", false)
	}
	if previous == current {
		if _, transitionPending, err := ReadBootPreviousAppVersion(ctx, sqlDB); err != nil {
			return err
		} else if transitionPending {
			return RecordAppVersionTransition(ctx, sqlDB, current, "", false)
		}
		return nil
	}
	return RecordAppVersionTransition(ctx, sqlDB, current, previous, true)
}
