package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// Retain before-images unavailable from repository objects or history until the window settles.
const (
	windowRetainFiles = 8192
	windowRetainBytes = 256 << 20
)

// windowStart is how one observation of a window began.
type windowStart struct {
	// path is a folder or file beyond the project, or empty for the attached roots.
	path string
	// snapshotID is empty for an exact file and for a folder that did not exist.
	snapshotID string
	exact      *outsideExactState
}

func (s windowStart) row(w *openCommandWindow) db.UpsertSourceCommandWindowStartParams {
	out := db.UpsertSourceCommandWindowStartParams{
		WindowID: w.id, Path: s.path, SessionScratch: w.sessionScratch,
		SnapshotID: sql.NullString{String: s.snapshotID, Valid: s.snapshotID != ""},
	}
	if s.exact != nil {
		out.ExactFile, out.FileSha256, out.FileSize = 1, s.exact.sha256, s.exact.size
	}
	return out
}

// retainedSet is the before-images that share one window's budget.
type retainedSet struct {
	mu    sync.Mutex
	shas  map[string]struct{}
	bytes int64
}

func newRetainedSet() *retainedSet {
	return &retainedSet{shas: make(map[string]struct{})}
}

// startRetention stores before-images that history and Git cannot supply.
type startRetention struct {
	objects   *sourceblob.Store
	queries   *db.Queries
	snapshots *sourcesnapshot.Store
	// files and bytes bound what one window keeps.
	files int
	bytes int64
}

// Retain keeps the lists the window began from, and with them every stored
// content they name, until the window settles. Content that is not stored yet is
// added up to the window's budget.
func (r *startRetention) Retain(ctx context.Context, w *openCommandWindow, starts ...windowStart) error {
	if r.snapshots == nil {
		return nil
	}
	held := w.retained
	held.mu.Lock()
	defer held.mu.Unlock()
	// A new object's file is reclaimable until its row commits.
	release := r.objects.AcquireReferenceLease()
	defer release()
	for _, start := range starts {
		if err := r.queries.UpsertSourceCommandWindowStart(ctx, start.row(w)); err != nil {
			return err
		}
		if start.snapshotID == "" {
			continue
		}
		if err := r.storeObjects(ctx, w.id, start.snapshotID, held); err != nil {
			return err
		}
	}
	return nil
}

// Objects shared by snapshots count once against retention.
func (r *startRetention) storeObjects(ctx context.Context, windowID, snapshotID string, held *retainedSet) error {
	entries, err := r.snapshots.HashedEntries(ctx, snapshotID, sourceblob.MaxRevisionContentBytes, r.files+1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, ok := held.shas[entry.SHA256]; ok {
			continue
		}
		if len(held.shas) >= r.files {
			slog.InfoContext(ctx, "command window start retention bounded",
				"window_id", windowID, "limit", r.files)
			return nil
		}
		if held.bytes+entry.Size > r.bytes {
			slog.InfoContext(ctx, "command window start retention bounded by size",
				"window_id", windowID, "retained_bytes", held.bytes, "limit", r.bytes)
			return nil
		}
		if !entry.Stored {
			stored, err := r.store(ctx, entry.Entry)
			if err != nil {
				return err
			}
			if !stored {
				continue
			}
		}
		held.shas[entry.SHA256] = struct{}{}
		held.bytes += entry.Size
	}
	return nil
}

// store reports false for a file that already moved on; the pass that admits it
// records what it can.
func (r *startRetention) store(ctx context.Context, entry sourcesnapshot.Entry) (bool, error) {
	raw, err := r.snapshots.Bytes(ctx, entry)
	if errors.Is(err, sourcesnapshot.ErrContentUnavailable) {
		return false, ctx.Err()
	}
	if err != nil {
		return false, err
	}
	rel, stored, oids, err := r.objects.Put(ctx, entry.SHA256, raw)
	if err != nil {
		return false, err
	}
	return true, r.queries.UpsertSourceBlobObject(ctx, db.UpsertSourceBlobObjectParams{
		Sha256: entry.SHA256, Size: int64(len(raw)), StoredSize: stored, StorageRelpath: rel,
		GitOidSha1: oids.SHA1, GitOidSha256: oids.SHA256,
	})
}
