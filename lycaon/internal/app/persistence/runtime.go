package persistence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hostlock"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/version"
	"github.com/lycaon/lycaon/internal/webindex"
)

type Runtime struct {
	startup      startupprotocol.Sink
	logger       *slog.Logger
	resources    ResourceLifetime
	Revision     uint64
	Retention    db.RetentionConfig
	Database     *db.Store
	Path         string
	Directory    string
	Claim        *hostlock.Claim
	Sessions     *store.Repositories
	Projects     *project.SQLRegistry
	SourceLedger *sourceledger.Store
	WebIndex     *webindex.Store
	UpgradeReady func() error
	// CommitObserver sees each write transaction on the store as it commits.
	CommitObserver db.CommitObserver
	// WatchRevisions configures transactional table revision tracking on the host DB.
	WatchRevisions *db.WatchRevisionConfig
	watchWake      *watchWakeSlot
}

type watchWakeSlot struct {
	mu sync.RWMutex
	fn func([]db.WakeHintEntry)
}

// SetWatchWakeHintHandler registers the live wake-hint consumer for committed
// transactional watched-table writes.
func (b *Runtime) SetWatchWakeHintHandler(fn func([]db.WakeHintEntry)) {
	if b.watchWake == nil {
		b.watchWake = &watchWakeSlot{}
	}
	b.watchWake.mu.Lock()
	b.watchWake.fn = fn
	b.watchWake.mu.Unlock()
}

func (b *Runtime) dispatchWatchWakeHint(entries []db.WakeHintEntry) {
	if b.watchWake == nil {
		return
	}
	b.watchWake.mu.RLock()
	fn := b.watchWake.fn
	b.watchWake.mu.RUnlock()
	if fn != nil {
		fn(entries)
	}
}

func defaultWatchRevisionTables() map[string]bool {
	tables := map[string]bool{}
	for _, rel := range recordrelations.All() {
		if rel.Watch == nil || rel.Watch.UnwatchableReason != "" {
			continue
		}
		for _, inp := range rel.Watch.RevisionInputs {
			if inp.Contract == recordrelations.WatchContractTransactional && inp.Table != "" {
				tables[strings.ToLower(strings.TrimSpace(inp.Table))] = true
			}
		}
		for _, ke := range rel.Watch.Kinds {
			for _, inp := range ke.RevisionInputs {
				if inp.Contract == recordrelations.WatchContractTransactional && inp.Table != "" {
					tables[strings.ToLower(strings.TrimSpace(inp.Table))] = true
				}
			}
		}
	}
	return tables
}

func (b *Runtime) Open(ctx context.Context, dbPath string, startup startupprotocol.Sink, logger *slog.Logger, resources ResourceLifetime) error {
	b.startup, b.logger, b.resources = startup, logger, resources
	if b.watchWake == nil {
		b.watchWake = &watchWakeSlot{}
	}
	var err error
	// Hold the store lease across restore, schema setup, and serving.
	claim, err := hostlock.AcquireStore(dbPath)
	if err != nil {
		return err
	}
	b.Claim = claim
	configDir := filepath.Dir(dbPath)
	b.resources.Track("blobstore-cursors", 135, func(context.Context) error {
		blobstore.ReleaseRoot(configDir)
		return nil
	})
	b.resources.Track("fseffect-parent-cache", 136, func(context.Context) error {
		fseffect.ReleaseCachedParents(configDir)
		return nil
	})
	b.resources.Track("instance-lock", 140, func(context.Context) error { claim.Release(); return nil })
	if err := db.ResumeStoreUpgrade(dbPath); err != nil {
		return fmt.Errorf("resume store upgrade before restore: %w", err)
	}
	if err := backup.CleanupInterruptedTransfers(configDir, dbPath); err != nil {
		b.logger.WarnContext(ctx, "could not clean interrupted backup transfers", "error", err)
	}
	if err := backup.ApplyPending(ctx, configDir); err != nil {
		return fmt.Errorf("apply staged restore before open: %w", err)
	}
	switch {
	case db.FreshEnabled():
		if err := localdata.ResetStoreCoupled(ctx, dbPath); err != nil {
			return fmt.Errorf("fresh development state: %w", err)
		}
		b.logger.InfoContext(ctx, "store-coupled development state wiped (LYCAON_DB_FRESH)", "path", dbPath)
	case db.FreshRequested():
		b.logger.WarnContext(ctx, "LYCAON_DB_FRESH ignored on the production channel", "path", dbPath)
	}
	db.SetRunningAppVersion(version.Version)
	if b.WatchRevisions == nil {
		if tables := defaultWatchRevisionTables(); len(tables) > 0 {
			b.WatchRevisions = &db.WatchRevisionConfig{
				StoreName:     "main",
				WatchedTables: tables,
				OnWakeHint:    b.dispatchWatchWakeHint,
			}
		}
	}
	b.Database, err = b.openUpgradeableStore(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	b.resources.SetDB(b.Database)
	if err := claim.BindStore(); err != nil {
		return err
	}
	b.Path = dbPath
	b.Directory = filepath.Dir(dbPath)
	b.logger.InfoContext(ctx, "sqlite store", "path", dbPath)
	// Co-locate the cache with its store data root.
	indexPath := filepath.Join(filepath.Dir(dbPath), "web-index.db")
	if idx, ierr := webindex.Open(ctx, indexPath); ierr != nil {
		b.logger.WarnContext(ctx, "web index unavailable", "path", indexPath, "error", ierr)
	} else {
		b.WebIndex = idx
		b.resources.Track("web-index", 100, func(context.Context) error { return idx.Close() })
		b.logger.InfoContext(ctx, "web index", "path", indexPath)
	}
	b.Retention = db.DefaultRetention()
	b.Revision, err = db.BumpStoreRevision(ctx, b.Database)
	if err != nil {
		return fmt.Errorf("store revision: %w", err)
	}

	if err := store.MigratePromptRecovery(ctx, b.Database, b.Directory); err != nil {
		return fmt.Errorf("protect prompt recovery storage: %w", err)
	}
	b.Sessions = store.NewSQL(b.Database)
	b.Projects = project.NewSQLRegistry(b.Database)
	releasePolicyRoots := wireAgentPolicyRoots(ctx, b.Projects)
	b.resources.Track("agent-policy-roots", 160, func(context.Context) error { releasePolicyRoots(); return nil })
	b.SourceLedger = sourceledger.New(b.Database, filepath.Join(b.Directory, enginepaths.SourceContentDirName), sourceledger.Timing{After: time.After})
	b.SourceLedger.Content.SetGuard(b)
	b.SourceLedger.SetContentWithheld(floorCatalogContent(db.New(b.Database)))
	b.SourceLedger.Git.SetGitReader(gitStateReader{mgr: git.NewManager()})
	b.trackSourceStorage()
	return nil
}

// floorCatalogContent withholds the bytes of files the key-material and
// credential-store floors protect, so history keeps their identity only. A path
// whose root is gone can never be classified, and is withheld.
func floorCatalogContent(queries *db.Queries) func(context.Context, string, string, string) (bool, error) {
	return func(ctx context.Context, projectID, rootID, rel string) (bool, error) {
		var abs string
		outside, err := queries.GetProjectOutsideRootID(ctx, projectID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("read project outside root: %w", err)
		}
		if err == nil && outside == rootID {
			abs = projectroot.OutsideAbs(rel)
		} else {
			root, err := queries.GetProjectRootByID(ctx, db.GetProjectRootByIDParams{ID: rootID, ProjectID: projectID})
			if errors.Is(err, sql.ErrNoRows) {
				return true, nil
			}
			if err != nil {
				return false, fmt.Errorf("read project root: %w", err)
			}
			abs = filepath.Join(root.Path, filepath.FromSlash(rel))
		}
		return confine.ClassifyBlockedWrite(abs).Kind != confine.WriteSubjectOrdinary, nil
	}
}

func (b *Runtime) trackSourceStorage() {
	if b.SourceLedger == nil || b.SourceLedger.Snapshots == nil {
		return
	}
	baselines := b.SourceLedger.Baselines
	snapshots := b.SourceLedger.Snapshots
	b.resources.Track("worker-baselines", 81, func(context.Context) error { return baselines.Close() })
	b.resources.Track("source-snapshots", 82, func(context.Context) error { return snapshots.Close() })
}

type ResourceLifetime interface {
	Track(string, int, func(context.Context) error)
	SetDB(*db.Store)
}

// wireAgentPolicyRoots protects the agent policy of every registered project,
// which other sessions load while this invocation is rooted elsewhere. A
// failed read keeps the last roots it saw.
func wireAgentPolicyRoots(ctx context.Context, registry *project.SQLRegistry) func() {
	var last atomic.Pointer[[]string]
	return confine.SetAgentPolicyRootsSource(func() []string {
		paths, err := registry.RootPaths(context.WithoutCancel(ctx))
		if err != nil {
			if kept := last.Load(); kept != nil {
				return *kept
			}
			return nil
		}
		last.Store(&paths)
		return paths
	})
}
