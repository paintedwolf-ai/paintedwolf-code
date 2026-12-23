package outputviews

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// SetReachAuthorizer binds the live session/root check before sharing the
// manager. The check covers native reads, recovery and external handoff.
func (m *Manager) SetReachAuthorizer(check func(context.Context, View) (bool, error)) {
	m.authorizeReach = check
}

func (m *Manager) checkReachLocked(ctx context.Context, v View, dir string) error {
	if v.Origin != OriginReach || m.authorizeReach == nil {
		return nil
	}
	allowed, err := m.authorizeReach(ctx, v)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	return errors.Join(errReachWithdrawn, m.withdrawReachLocked(context.WithoutCancel(ctx), v, dir))
}

func (m *Manager) withdrawReachLocked(ctx context.Context, v View, dir string) error {
	// A substituted directory must keep the binding visible to the pre-launch
	// check until cleanup can succeed. Never leave it exposed as an orphan.
	if err := m.removeTamperedDerived(v, dir); err != nil {
		return err
	}
	_, err := m.database.ExecContext(ctx, `DELETE FROM session_output_views
 WHERE host_id=? AND session_id=? AND origin='reach'`, v.HostID, v.SessionID)
	return err
}

// AdvanceReach replaces only the selected reach binding. Each generation
// lives in its own immutable screened blob. A stale writer cannot resurrect
// an evicted view or affect any other occurrence.
func (m *Manager) AdvanceReach(ctx context.Context, previous View, req PublishRequest) (View, error) {
	parsed, ok := scratch.ParseReachOutputRel(previous.RelPath)
	if !ok || parsed.HostID != previous.HostID || previous.Origin != OriginReach ||
		req.SessionID != previous.SessionID || req.ProjectID != previous.ProjectID || req.OccurrenceKey != previous.OccurrenceKey ||
		req.Origin != OriginReach || req.OutputDir == "" || req.Representation != RepresentationText || !req.Complete ||
		req.RetainedBytes < 0 || req.OriginalBytes < 0 {
		return View{}, ErrOccurrenceConflict
	}
	space, unlock := m.lockSpace(previous.SessionID)
	defer unlock()
	current, found, err := m.lookupByRelPath(ctx, previous.SessionID, previous.RelPath)
	if err != nil {
		return View{}, err
	}
	if !found || current.BlobSHA256 != previous.BlobSHA256 || current.OccurrenceKey != previous.OccurrenceKey {
		return View{}, ErrOccurrenceConflict
	}
	if err := m.checkReachLocked(ctx, current, req.OutputDir); err != nil {
		return View{}, err
	}
	if req.BlobSHA256 == previous.BlobSHA256 {
		return current, nil
	}

	if err := m.bindReachGeneration(ctx, space, current, req); err != nil {
		return View{}, err
	}
	current.BlobRelPath, current.BlobSHA256 = req.BlobRelPath, req.BlobSHA256
	current.OriginalBytes, current.RetainedBytes = req.OriginalBytes, req.RetainedBytes
	if err := m.placeLocked(ctx, space, current, req.OutputDir); err != nil {
		return View{}, err
	}
	current.Placement = PlacementPresent
	return current, nil
}

// bindReachGeneration names a verified new generation before its file replaces
// the old one, so a pending row always leads recovery to the new content. A
// generation that cannot get room leaves the old one bound.
func (m *Manager) bindReachGeneration(ctx context.Context, space *sessionSpace, current View, req PublishRequest) error {
	// The stored copy stays pinned until the row refers to it.
	release := bloblifecycle.AcquirePublication(m.dataDir)
	defer release()
	path := tooloutput.DiskPath(project.HostDataDir(m.dataDir, req.ProjectID), req.BlobRelPath)
	spool, err := readVerifiedBlobToSpool(ctx, path, req.BlobRelPath, req.BlobSHA256, req.RetainedBytes)
	if err != nil {
		return err
	}
	if err := spool.Close(); err != nil {
		return err
	}
	if err := m.makeRoomLocked(ctx, space, current.SessionID, req.OutputDir, current.HostID, req.RetainedBytes); err != nil {
		return err
	}
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views
 SET blob_rel_path=?, blob_sha256=?, retained_bytes=?, original_bytes=?, placement='pending'
 WHERE host_id=? AND session_id=? AND blob_sha256=?`,
		req.BlobRelPath, req.BlobSHA256, req.RetainedBytes, req.OriginalBytes,
		current.HostID, current.SessionID, current.BlobSHA256)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrOccurrenceConflict, err)
	}
	return nil
}
