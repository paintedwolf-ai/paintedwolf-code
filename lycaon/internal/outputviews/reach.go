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
	if v.Origin != "reach" || m.authorizeReach == nil {
		return nil
	}
	allowed, err := m.authorizeReach(ctx, v)
	if err != nil {
		return err
	}
	if allowed {
		return nil
	}
	return errors.Join(ErrOutputViewUnavailable, m.withdrawReachLocked(context.WithoutCancel(ctx), v, dir))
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
	if !ok || parsed.HostID != previous.HostID || previous.Origin != "reach" ||
		req.SessionID != previous.SessionID || req.ProjectID != previous.ProjectID || req.OccurrenceKey != previous.OccurrenceKey ||
		req.Origin != "reach" || req.OutputDir == "" || req.Representation != RepresentationText || !req.Complete ||
		req.RetainedBytes < 0 || req.OriginalBytes < 0 {
		return View{}, ErrOccurrenceConflict
	}
	if req.RetainedBytes > m.maxSessionBytes {
		return View{}, ErrQuotaExceeded
	}
	unlockOccurrence := m.lockView(previous.SessionID, "occ:"+previous.OccurrenceKey)
	defer unlockOccurrence()
	unlock := m.lockView(previous.SessionID, previous.RelPath)
	defer unlock()
	current, found, err := m.lookupByRelPath(ctx, previous.SessionID, previous.RelPath)
	if err != nil {
		return View{}, err
	}
	if !found || current != previous {
		return View{}, ErrOccurrenceConflict
	}
	if err := m.checkReachLocked(ctx, current, req.OutputDir); err != nil {
		return View{}, err
	}
	if req.BlobSHA256 == previous.BlobSHA256 {
		return current, nil
	}

	// Commit verified custody before the atomic rename. If the rename or
	// materialized flag fails, the pending binding owns restart/next-read
	// recovery and no partially written file can be observed.
	release := bloblifecycle.AcquirePublication(m.dataDir)
	defer release()
	path := tooloutput.DiskPath(project.HostDataDir(m.dataDir, req.ProjectID), req.BlobRelPath)
	spool, err := readVerifiedBlobToSpool(ctx, path, req.BlobRelPath, req.BlobSHA256, req.RetainedBytes)
	if err != nil {
		return View{}, err
	}
	defer func() { _ = spool.Close() }()
	reader, err := spool.Reader()
	if err != nil {
		return View{}, err
	}
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views
 SET blob_rel_path=?, blob_sha256=?, retained_bytes=?, original_bytes=?, materialized=0
 WHERE host_id=? AND session_id=? AND occurrence_key=? AND origin='reach' AND blob_sha256=?
 AND (SELECT COALESCE(SUM(retained_bytes),0) FROM session_output_views
 WHERE session_id=? AND host_id<>?)<=?`,
		req.BlobRelPath, req.BlobSHA256, req.RetainedBytes, req.OriginalBytes,
		previous.HostID, req.SessionID, req.OccurrenceKey, previous.BlobSHA256,
		req.SessionID, previous.HostID, m.maxSessionBytes-req.RetainedBytes)
	if err != nil {
		return View{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return View{}, errors.Join(ErrQuotaExceeded, err)
	}
	if err := scratch.PublishReachOutput(req.OutputDir, parsed, reader); err != nil {
		return View{}, err
	}
	m.deleteCachedStat(current.SessionID, current.RelPath)
	res, err = m.database.ExecContext(context.WithoutCancel(ctx), `UPDATE session_output_views SET materialized=1
 WHERE host_id=? AND session_id=? AND blob_sha256=?`, current.HostID, current.SessionID, req.BlobSHA256)
	if err != nil {
		return View{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return View{}, errors.Join(ErrOutputViewUnavailable, err, m.removeTamperedDerived(current, req.OutputDir))
	}
	current.BlobRelPath, current.BlobSHA256 = req.BlobRelPath, req.BlobSHA256
	current.OriginalBytes, current.RetainedBytes = req.OriginalBytes, req.RetainedBytes
	return current, nil
}
