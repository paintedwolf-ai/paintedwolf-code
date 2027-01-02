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

	"golang.org/x/sync/errgroup"
)

// Retain before-images unavailable from repository objects or history until the window settles.
const (
	windowRetainFiles = 8192
	windowRetainBytes = 256 << 20
)

const (
	// retainBatchBytes bounds what one batch holds in memory.
	retainBatchBytes  = 16 << 20
	retainReadsAtOnce = 16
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
	sqlDB     db.Handle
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

// Objects shared by snapshots count once against retention. An error leaves
// nothing held that is not stored.
func (r *startRetention) storeObjects(ctx context.Context, windowID, snapshotID string, held *retainedSet) error {
	entries, err := r.snapshots.HashedEntries(ctx, snapshotID, sourceblob.MaxRevisionContentBytes, r.files+1)
	if err != nil {
		return err
	}
	var batch []sourcesnapshot.Entry
	var batchBytes int64
	for len(entries) > 0 {
		entry := entries[0]
		if _, ok := held.shas[entry.SHA256]; ok {
			entries = entries[1:]
			continue
		}
		full := len(held.shas) >= r.files || held.bytes+entry.Size > r.bytes
		if full && len(batch) == 0 {
			slog.InfoContext(ctx, "command window start retention bounded", "window_id", windowID,
				"retained_files", len(held.shas), "file_limit", r.files, "retained_bytes", held.bytes, "byte_limit", r.bytes)
			return nil
		}
		if full || len(batch) == sourceblob.PutTogether || batchBytes >= retainBatchBytes {
			if err := r.store(ctx, batch, held); err != nil {
				return err
			}
			// The same entry is looked at again: a file that moved on gave its room back.
			batch, batchBytes = batch[:0], 0
			continue
		}
		entries = entries[1:]
		held.add(entry.Entry)
		if !entry.Stored {
			batch, batchBytes = append(batch, entry.Entry), batchBytes+entry.Size
		}
	}
	return r.store(ctx, batch, held)
}

func (s *retainedSet) add(entry sourcesnapshot.Entry) {
	s.shas[entry.SHA256] = struct{}{}
	s.bytes += entry.Size
}

func (s *retainedSet) drop(entry sourcesnapshot.Entry) {
	delete(s.shas, entry.SHA256)
	s.bytes -= entry.Size
}

// store keeps the contents of held files, and records them once their objects
// are stable. It lets go of what it could not store. A file that already moved
// on is no error; the pass that admits it records what it can.
func (r *startRetention) store(ctx context.Context, entries []sourcesnapshot.Entry, held *retainedSet) (err error) {
	stored := false
	read, contents := make([]bool, len(entries)), make([][]byte, len(entries))
	defer func() {
		for i, entry := range entries {
			if !stored || !read[i] {
				held.drop(entry)
			}
		}
	}()
	var reads errgroup.Group
	reads.SetLimit(retainReadsAtOnce)
	for i, entry := range entries {
		reads.Go(func() error {
			raw, err := r.snapshots.Bytes(ctx, entry)
			if errors.Is(err, sourcesnapshot.ErrContentUnavailable) {
				return ctx.Err()
			}
			read[i], contents[i] = err == nil, raw
			return err
		})
	}
	if err := reads.Wait(); err != nil {
		return err
	}
	var bodies []sourceblob.Body
	for i, entry := range entries {
		if read[i] {
			bodies = append(bodies, sourceblob.Body{SHA256: entry.SHA256, Plain: contents[i]})
		}
	}
	if len(bodies) == 0 {
		return nil
	}
	objects, err := r.objects.PutMany(ctx, bodies)
	if err != nil {
		return err
	}
	err = db.InTx(ctx, r.sqlDB, r.queries, nil, func(q *db.Queries, _ *sql.Tx) error {
		for i, body := range bodies {
			if err := q.UpsertSourceBlobObject(ctx, *objectParams(body, objects[i])); err != nil {
				return err
			}
		}
		return nil
	})
	stored = err == nil
	return err
}
