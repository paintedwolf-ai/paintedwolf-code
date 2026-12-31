package sourcecatalog

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/repochange"
)

// wholeTreeChange names the root when the changed paths are not known.
var wholeTreeChange = repochange.WorktreeChange{Path: ".", Kind: repochange.WorktreeChangeResync}

// reportMissedChanges publishes what a whole-tree read found and the watch never
// said, the way the watch would have.
func reportMissedChanges(ctx context.Context, root Root, changes []repochange.WorktreeChange) {
	if len(changes) == 0 {
		return
	}
	watched := make([]repochange.WorktreeChange, len(changes))
	for i, change := range changes {
		if change.Kind != repochange.WorktreeChangeResync {
			change.Path = filepath.Join(root.Path, filepath.FromSlash(change.Path))
		}
		watched[i] = change
	}
	slog.InfoContext(ctx, "source catalog found changes its watch did not report", "root", root.ID, "changes", len(changes))
	repochange.NotifyWorktreeChangesDebouncedWithCause(ctx, root.watchRoot(), watched, repochange.SourceWatcher, repochange.CauseWatcherDrop)
}

// missedRecheck says whether the next whole-tree pass looks for changes no event
// reported, and holds those an interrupted one found. Its lock is the innermost:
// it may be taken under the store's and is never held across a call.
type missedRecheck struct {
	mu    sync.Mutex
	due   bool
	found []repochange.WorktreeChange
}

func (r *missedRecheck) request() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.due = true
}

// take reports whether a recheck is due and hands it to the calling pass.
func (r *missedRecheck) take() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	due := r.due
	r.due = false
	return due
}

// keep holds what an interrupted recheck found for the pass that repeats it.
func (r *missedRecheck) keep(changes []repochange.WorktreeChange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.due = true
	r.found = append(r.found, changes...)
	if len(r.found) > maxPendingTreePaths {
		r.found = []repochange.WorktreeChange{wholeTreeChange}
	}
}

func (r *missedRecheck) report(ctx context.Context, root Root, changes []repochange.WorktreeChange) {
	r.mu.Lock()
	changes = append(r.found, changes...)
	r.found = nil
	r.mu.Unlock()
	reportMissedChanges(ctx, root, changes)
}

// beginSweep prepares a whole-tree pass and reports whether it looks for changes
// no event reported. Listings are kept while their directory is watched, which
// proves nothing about a watch that can miss a change.
func (s *indexStore) beginSweep() bool {
	watch := repochange.Coverage(s.root.watchRoot())
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.unread && watch.Complete && !watch.Proven {
		s.invalidateObservationsLocked(nil)
	}
	s.unread = false
	return s.recheck.take()
}

// Drift kinds, in the order of what a reader has to do about them.
const (
	driftMembership = iota
	driftContent
	driftType
)

// watchDrift records every row this pass changes. A directory's own size and
// time only repeat what its entries say.
func (w *indexWalk) watchDrift(ctx context.Context) error {
	_, err := w.db.ExecContext(ctx, `
CREATE TEMP TABLE drift(id INTEGER PRIMARY KEY, path TEXT NOT NULL, was INTEGER NOT NULL, kind INTEGER NOT NULL);
CREATE TEMP TRIGGER drift_insert AFTER INSERT ON nodes WHEN new.indexed=1
 BEGIN INSERT INTO drift(path,was,kind) VALUES(new.path,0,0); END;
CREATE TEMP TRIGGER drift_update AFTER UPDATE ON nodes WHEN old.indexed<>new.indexed
 OR old.is_dir<>new.is_dir OR old.symlink<>new.symlink
 OR (new.is_dir=0 AND (old.size<>new.size OR old.mode<>new.mode OR old.modified<>new.modified))
 BEGIN INSERT INTO drift(path,was,kind) VALUES(new.path,old.indexed,
 CASE WHEN old.is_dir<>new.is_dir OR old.symlink<>new.symlink THEN 2
 WHEN new.is_dir=0 AND (old.size<>new.size OR old.mode<>new.mode OR old.modified<>new.modified) THEN 1 ELSE 0 END); END;`)
	w.drift = err == nil
	return err
}

// missedChanges compares each row the pass touched with what it was before. A
// row the pass admitted and then refused again did not change.
func (w *indexWalk) missedChanges(ctx context.Context) []repochange.WorktreeChange {
	changes, err := w.readDrift(ctx)
	if err != nil {
		slog.WarnContext(ctx, "source catalog could not name the changes it found", "root", w.store.root.ID, "error", err)
		return []repochange.WorktreeChange{wholeTreeChange}
	}
	return changes
}

func (w *indexWalk) readDrift(ctx context.Context) ([]repochange.WorktreeChange, error) {
	rows, err := w.db.QueryContext(ctx, `SELECT d.path, f.was, COALESCE(n.indexed,0), d.kind
 FROM (SELECT path, MIN(id) AS first, MAX(kind) AS kind FROM drift GROUP BY path) d
 JOIN drift f ON f.id=d.first LEFT JOIN nodes n ON n.path=d.path
 WHERE d.path<>'.' ORDER BY d.path`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var changes []repochange.WorktreeChange
	for rows.Next() {
		var rel string
		var was, is bool
		var kind int
		if err := rows.Scan(&rel, &was, &is, &kind); err != nil {
			return nil, err
		}
		change := repochange.WorktreeChange{Path: rel, Kind: repochange.WorktreeChangeStructural}
		switch {
		case was != is:
		case !is || kind == driftMembership:
			continue
		case kind == driftContent:
			change.Kind = repochange.WorktreeChangeContent
		}
		if len(changes) == maxPendingTreePaths {
			return []repochange.WorktreeChange{wholeTreeChange}, nil
		}
		changes = append(changes, change)
	}
	return changes, rows.Err()
}

// snapshotChanges lists how after differs from before.
func snapshotChanges(before, after Snapshot) []repochange.WorktreeChange {
	old := make(map[string]Entry, len(before.Entries))
	for _, entry := range before.Entries {
		old[entry.Path] = entry
	}
	var changes []repochange.WorktreeChange
	for _, entry := range after.Entries {
		previous, known := old[entry.Path]
		delete(old, entry.Path)
		switch {
		case !known || previous.IsDir != entry.IsDir || previous.IsSymlink != entry.IsSymlink:
			changes = append(changes, repochange.WorktreeChange{Path: entry.Path, Kind: repochange.WorktreeChangeStructural})
		case !entry.IsDir && (previous.Size != entry.Size || previous.Mode != entry.Mode || !previous.Modified.Equal(entry.Modified)):
			changes = append(changes, repochange.WorktreeChange{Path: entry.Path, Kind: repochange.WorktreeChangeContent})
		}
	}
	for rel := range old {
		changes = append(changes, repochange.WorktreeChange{Path: rel, Kind: repochange.WorktreeChangeStructural})
	}
	if len(changes) > maxPendingTreePaths {
		return []repochange.WorktreeChange{wholeTreeChange}
	}
	return changes
}
