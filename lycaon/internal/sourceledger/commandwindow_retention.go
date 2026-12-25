package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// Retain before-images unavailable from repository objects or history until the window settles.
const (
	windowRetainFiles = 8192
	windowRetainBytes = 256 << 20
)

// retainedSet tracks the shared before-image budget of one window.
type retainedSet struct {
	mu    sync.Mutex
	shas  map[string]struct{}
	bytes int64
}

func newRetainedSet() *retainedSet {
	return &retainedSet{shas: make(map[string]struct{})}
}

// startRetention pins before-images that history and Git cannot supply.
type startRetention struct {
	objects   *sourceblob.Store
	queries   *db.Queries
	recordMu  *sync.Mutex
	snapshots *sourcesnapshot.Store
	sqlDB     db.Handle
	// prepare stores content for a path, or nothing when its bytes are withheld.
	prepare func(ctx context.Context, projectID, rootID, rel, sha string, content []byte, kind string) (*db.UpsertSourceBlobObjectParams, error)
	// files and bytes bound what one window keeps.
	files int
	bytes int64
}

// retainedObject is one before-image a call pins.
type retainedObject struct {
	sha  string
	size int64
}

// Retain pins available before-images until the window settles or reaches its budget.
func (r *startRetention) Retain(ctx context.Context, window *openCommandWindow, snapshotIDs ...string) error {
	held := window.retained
	if r.snapshots == nil || held == nil {
		return nil
	}
	held.mu.Lock()
	defer held.mu.Unlock()
	// New objects are reclaimable until pinned, so the lease spans the pin.
	release := r.objects.AcquireReferenceLease()
	defer release()
	var pins []retainedObject
	var err error
	for _, snapshotID := range snapshotIDs {
		if snapshotID == "" {
			continue
		}
		if pins, err = r.storeObjects(ctx, window, snapshotID, pins); err != nil {
			break
		}
	}
	if err != nil {
		return err
	}
	if err := r.pin(context.WithoutCancel(ctx), window.id, pins); err != nil {
		return err
	}
	for _, pin := range pins {
		held.shas[pin.sha] = struct{}{}
		held.bytes += pin.size
	}
	return nil
}

// Objects shared by snapshots count once against retention.
func (r *startRetention) storeObjects(ctx context.Context, window *openCommandWindow, snapshotID string, pins []retainedObject) ([]retainedObject, error) {
	held := window.retained
	entries, err := r.snapshots.HashedEntries(ctx, snapshotID, sourceblob.MaxRevisionContentBytes, r.files+1)
	if err != nil {
		return pins, err
	}
	files, bytes := len(held.shas)+len(pins), held.bytes
	for _, pin := range pins {
		bytes += pin.size
	}
	chosen := make(map[string]struct{}, len(pins))
	for _, pin := range pins {
		chosen[pin.sha] = struct{}{}
	}
	for _, entry := range entries {
		if _, ok := held.shas[entry.SHA256]; ok {
			continue
		}
		if _, ok := chosen[entry.SHA256]; ok {
			continue
		}
		if files >= r.files {
			slog.InfoContext(ctx, "command window start retention bounded",
				"window_id", window.id, "limit", r.files)
			return pins, nil
		}
		if bytes+entry.Size > r.bytes {
			slog.InfoContext(ctx, "command window start retention bounded by size",
				"window_id", window.id, "retained_bytes", bytes, "limit", r.bytes)
			return pins, nil
		}
		if _, err := r.queries.GetSourceBlobObject(ctx, entry.SHA256); err == nil {
			pins = append(pins, retainedObject{sha: entry.SHA256, size: entry.Size})
			chosen[entry.SHA256] = struct{}{}
			files, bytes = files+1, bytes+entry.Size
			continue
		} else if !errors.Is(err, sql.ErrNoRows) {
			return pins, err
		}
		raw, err := r.snapshots.Bytes(ctx, entry)
		if errors.Is(err, sourcesnapshot.ErrContentUnavailable) {
			// Already moved on, or out of time; the pass that admits it records what it can.
			if ctx.Err() != nil {
				return pins, ctx.Err()
			}
			continue
		}
		if err != nil {
			return pins, err
		}
		rootID, rel := window.recordedPath(entry)
		object, err := r.prepare(ctx, window.projectID, rootID, rel, entry.SHA256, raw, EntryKindFile)
		if err != nil {
			return pins, err
		}
		if object == nil {
			continue
		}
		if err := r.queries.UpsertSourceBlobObject(ctx, *object); err != nil {
			return pins, err
		}
		pins = append(pins, retainedObject{sha: entry.SHA256, size: int64(len(raw))})
		chosen[entry.SHA256] = struct{}{}
		files, bytes = files+1, bytes+int64(len(raw))
	}
	return pins, nil
}

// recordedPath is where history records a snapshot entry: its attached root, or
// the outside namespace.
func (w *openCommandWindow) recordedPath(entry sourcesnapshot.Entry) (rootID, rel string) {
	for _, root := range w.roots {
		if cleanRootPath(root.Path) == cleanRootPath(entry.RootPath) {
			return root.ID, entry.Path
		}
	}
	rel, _ = projectroot.OutsideRel(filepath.Join(entry.RootPath, filepath.FromSlash(entry.Path)))
	return w.outside.rootID, rel
}

func (r *startRetention) pin(ctx context.Context, windowID string, pins []retainedObject) error {
	if len(pins) == 0 {
		return nil
	}
	r.recordMu.Lock()
	defer r.recordMu.Unlock()
	tx, err := r.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	for _, pin := range pins {
		if err := q.InsertSourceCommandWindowObject(ctx, db.InsertSourceCommandWindowObjectParams{WindowID: windowID, Sha256: pin.sha}); err != nil {
			return err
		}
	}
	return tx.Commit()
}
