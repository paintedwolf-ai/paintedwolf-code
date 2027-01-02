package sourcesnapshot

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/lycaon/lycaon/internal/db"
)

// publishedRoot is one root's converged generation.
type publishedRoot struct {
	root       Root
	manifest   rootManifest
	boundaries []Boundary
}

// publish commits a snapshot over the pinned manifests. A tracked capture moves its head.
func (s *Store) publish(ctx context.Context, req Request, roots []publishedRoot, quality CaptureQuality, admissionMode AdmissionMode) (Snapshot, error) {
	out := Snapshot{
		RootsKey: rootsKey(req.Roots), Quality: quality.Normalized(),
		AdmissionMode: AdmissionMode(strings.TrimSpace(string(admissionMode))),
		CreatedAt:     time.Now().UTC(), Roots: append([]Root(nil), req.Roots...),
	}
	manifests := make([]string, len(roots))
	contentIDs := make([]string, len(roots))
	for i, root := range roots {
		manifests[i] = root.manifest.id
		contentIDs[i] = root.manifest.contentID
		out.FileCount += int(root.manifest.entryCount)
		out.TotalBytes += root.manifest.totalBytes
		out.Boundaries = append(out.Boundaries, root.boundaries...)
	}
	sort.Slice(out.Boundaries, func(i, j int) bool {
		if out.Boundaries[i].RootPath != out.Boundaries[j].RootPath {
			return out.Boundaries[i].RootPath < out.Boundaries[j].RootPath
		}
		return out.Boundaries[i].Path < out.Boundaries[j].Path
	})
	out.MerkleSHA256 = snapshotHash(out.Roots, contentIDs)
	out.ID = observationHash(out.MerkleSHA256, out.Boundaries)

	now := time.Now().UTC()
	if known, err := s.publishedAlready(ctx, req, out, now); err != nil || known {
		return out, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := q.UpsertSourceSnapshot(ctx, db.UpsertSourceSnapshotParams{
		ID: out.ID, RootsKey: out.RootsKey, MerkleSha256: out.MerkleSHA256,
		FileCount: int64(out.FileCount), TotalBytes: out.TotalBytes,
		CaptureQuality: string(out.Quality), CreatedTs: timelayout.Format(out.CreatedAt),
	}); err != nil {
		return Snapshot{}, err
	}
	for ordinal, root := range out.Roots {
		if err := q.InsertSourceSnapshotRoot(ctx, db.InsertSourceSnapshotRootParams{
			SnapshotID: out.ID, RootPath: root.Path, Ordinal: int64(ordinal), ManifestID: manifests[ordinal],
		}); err != nil {
			return Snapshot{}, err
		}
	}
	if err := q.DeleteSourceSnapshotBoundaries(ctx, out.ID); err != nil {
		return Snapshot{}, err
	}
	for _, b := range out.Boundaries {
		if err := q.InsertSourceSnapshotBoundary(ctx, db.InsertSourceSnapshotBoundaryParams{
			SnapshotID: out.ID, RootPath: b.RootPath, Path: b.Path,
			Reason: string(b.Reason), Detail: b.Detail, Entries: int64(b.Entries),
		}); err != nil {
			return Snapshot{}, err
		}
	}
	if !req.Unwatched {
		publishedTS := timelayout.Format(now)
		if err := q.InsertSourceSnapshotHead(ctx, db.InsertSourceSnapshotHeadParams{
			RootsKey:    out.RootsKey,
			SnapshotID:  out.ID,
			PublishedTs: publishedTS,
		}); err != nil {
			return Snapshot{}, err
		}
		if err := q.RefreshSourceSnapshotHead(ctx, db.RefreshSourceSnapshotHeadParams{
			RootsKey:      out.RootsKey,
			SnapshotID:    out.ID,
			PublishedTs:   publishedTS,
			RefreshBefore: headRefreshBefore(now),
		}); err != nil {
			return Snapshot{}, err
		}
	}
	return out, tx.Commit()
}

// headRefreshBefore renews a head once half of Retention has elapsed, so watched
// heads keep at least Retention/2 of liveness after publication without per-read
// writes.
func headRefreshBefore(now time.Time) string { return timelayout.Format(now.Add(-Retention / 2)) }

// publishedAlready reports whether the store records this publication in full, so
// that a capture of an unchanged tree writes nothing.
func (s *Store) publishedAlready(ctx context.Context, req Request, next Snapshot, now time.Time) (bool, error) {
	if !req.Unwatched {
		head, err := s.queries.GetSourceSnapshotHead(ctx, next.RootsKey)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil || head.SnapshotID != next.ID || head.PublishedTs < headRefreshBefore(now) {
			return false, err
		}
	}
	held, _, err := s.load(ctx, next.ID)
	if errors.Is(err, ErrSnapshotNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return (held.Quality == CaptureExact || held.Quality == next.Quality) && slices.Equal(held.Boundaries, next.Boundaries), nil
}
