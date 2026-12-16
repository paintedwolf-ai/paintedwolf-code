package outputviews

import (
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// ReachRecallAvailable reports whether the current grant can be rechecked.
func (m *Manager) ReachRecallAvailable() bool { return m != nil && m.authorizeReach != nil }

// ReadReachGeneration returns the current screened body and its page identity.
// A handle is a selector, never a grant. Missing, revoked and damaged views
// deliberately look alike to a caller that may only know the host ID.
func (m *Manager) ReadReachGeneration(ctx context.Context, session, projectID, dir, host string) (string, string, bool) {
	if !m.ReachRecallAvailable() || session == "" || projectID == "" || dir == "" {
		return "", "", false
	}
	path, err := (scratch.ReachOutput{HostID: host}).Path()
	if err != nil {
		return "", "", false
	}
	unlock := m.lockView(session, path)
	defer unlock()
	v, found, err := m.lookupByRelPath(ctx, session, path)
	if err != nil || !found || v.HostID != host || v.ProjectID != projectID || v.Origin != "reach" || !v.Complete || v.RetainedBytes <= 0 || v.RetainedBytes > m.maxSessionBytes {
		return "", "", false
	}
	if m.checkReachLocked(ctx, v, dir) != nil {
		return "", "", false
	}
	release := bloblifecycle.AcquirePublication(m.dataDir)
	defer release()
	blob := tooloutput.DiskPath(project.HostDataDir(m.dataDir, projectID), v.BlobRelPath)
	spool, err := readVerifiedBlobToSpool(ctx, blob, v.BlobRelPath, v.BlobSHA256, v.RetainedBytes)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = spool.Close() }()
	reader, err := spool.Reader()
	if err != nil {
		return "", "", false
	}
	data, err := io.ReadAll(reader)
	if err != nil || m.checkReachLocked(ctx, v, dir) != nil {
		return "", "", false
	}
	// Eviction can remove a binding while its file lock is held. Only expose
	// a fully published generation that still owns this exact materialization.
	var ok int
	err = m.database.QueryRowContext(ctx, `SELECT 1 FROM session_output_views
 WHERE host_id=? AND session_id=? AND project_id=? AND origin='reach' AND materialized=1 AND blob_sha256=?`, host, session, projectID, v.BlobSHA256).Scan(&ok)
	if err != nil || ok != 1 {
		return "", "", false
	}
	return string(data), v.BlobSHA256, true
}
