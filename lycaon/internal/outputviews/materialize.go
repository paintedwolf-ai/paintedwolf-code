package outputviews

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// VerifyAndRepairView verifies that relPath under outputDir belongs to
// sessionID, matches its durable digest, and is read-only. If missing or
// tampered, it repairs the derived file from its pinned retained blob.
func (m *Manager) VerifyAndRepairView(ctx context.Context, sessionID, outputDir, relPath string) error {
	if m == nil || m.database == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	outputDir = strings.TrimSpace(outputDir)
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if relPath == "" {
		return nil
	}
	_, isResult := scratch.ParseResultOutputRel(relPath)
	_, isReach := scratch.ParseReachOutputRel(relPath)
	if isResult || isReach {
		return m.verifyAndRepairCommitted(ctx, sessionID, outputDir, relPath)
	}
	if _, isLive := scratch.ParseLiveOutputRel(relPath); isLive {
		if sessionID == "" || outputDir == "" {
			return ErrOutputViewUnavailable
		}
		view, found, err := m.lookupByRelPath(ctx, sessionID, relPath)
		if err != nil {
			return err
		}
		if !found {
			// Active live files not yet finalized live only in @output until exit.
			return nil
		}
		unlock := m.lockView(sessionID, relPath)
		defer unlock()
		return m.verifyAndRepairLocked(ctx, view, outputDir, true)
	}
	if repairer := m.commandRepairer(); repairer != nil {
		return repairer.RepairCommandOutputView(ctx, sessionID, outputDir, relPath)
	}
	return nil
}

func (m *Manager) verifyAndRepairCommitted(ctx context.Context, sessionID, outputDir, relPath string) error {
	if sessionID == "" || outputDir == "" {
		return ErrOutputViewUnavailable
	}
	unlock := m.lockView(sessionID, relPath)
	defer unlock()
	view, found, err := m.lookupByRelPath(ctx, sessionID, relPath)
	if err != nil {
		return err
	}
	if !found {
		return ErrOutputViewNotFound
	}
	if err := m.checkReachLocked(ctx, view, outputDir); err != nil {
		return err
	}
	return m.verifyAndRepairLocked(ctx, view, outputDir, true)
}

// EnsureSessionViews prepares all committed views for sessionID before handing
// outputDir to a command, portable Python, or installed program. Healthy files
// matching the in-memory verified stat cache are skipped without rehashing.
func (m *Manager) EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error {
	if m == nil || m.database == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	outputDir = strings.TrimSpace(outputDir)
	if sessionID == "" || outputDir == "" {
		return nil
	}
	views, err := m.listSessionViews(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, view := range views {
		if err := ctx.Err(); err != nil {
			return err
		}
		if view.Origin == "reach" {
			// A cached stat proves neither the current generation nor live permission.
			err := m.verifyAndRepairCommitted(ctx, sessionID, outputDir, view.RelPath)
			if err == nil || errors.Is(err, ErrOutputViewNotFound) {
				continue
			}
			if errors.Is(err, ErrOutputViewUnavailable) {
				if _, statErr := os.Lstat(filepath.Join(outputDir, filepath.FromSlash(view.RelPath))); errors.Is(statErr, fs.ErrNotExist) {
					continue
				}
			}
			return err
		}
		if m.matchesCanonicalCached(view, outputDir) {
			continue
		}
		unlock := m.lockView(sessionID, view.RelPath)
		repairErr := m.verifyAndRepairLocked(ctx, view, outputDir, false)
		unlock()
		if repairErr != nil {
			if errors.Is(repairErr, ErrOutputViewUnavailable) || errors.Is(repairErr, ErrQuotaExceeded) {
				// Only allow continuing past an unavailable/quota view when
				// cleanup confirmed no stale or damaged derived file remains.
				abs := filepath.Join(outputDir, filepath.FromSlash(view.RelPath))
				if _, statErr := os.Lstat(abs); !errors.Is(statErr, fs.ErrNotExist) {
					return fmt.Errorf("%w: damaged derived file remains: %w", repairErr, statErr)
				}
				continue
			}
			return repairErr
		}
	}
	if repairer := m.commandRepairer(); repairer != nil {
		return repairer.EnsureCommandOutputViews(ctx, sessionID, outputDir)
	}
	return nil
}

func (m *Manager) verifyAndRepairLocked(ctx context.Context, view View, outputDir string, alwaysVerifyDigest bool) error {
	if m.verifyCanonicalResultView(view, outputDir, alwaysVerifyDigest) {
		return nil
	}

	if err := m.checkRepairQuota(ctx, view); err != nil {
		return errors.Join(err, m.removeTamperedDerived(view, outputDir))
	}
	if err := m.materializeViewLocked(ctx, view, outputDir); err != nil {
		return errors.Join(err, m.removeTamperedDerived(view, outputDir))
	}
	res, err := m.database.ExecContext(ctx, `UPDATE session_output_views SET materialized = 1 WHERE host_id = ? AND session_id = ?`, view.HostID, view.SessionID)
	if err != nil {
		return err
	}
	if affected, affErr := res.RowsAffected(); affErr != nil || affected != 1 {
		return errors.Join(ErrOutputViewNotFound, m.removeTamperedDerived(view, outputDir))
	}
	return nil
}

func (m *Manager) checkRepairQuota(ctx context.Context, view View) error {
	if m.maxSessionBytes <= 0 {
		return nil
	}
	var used int64
	if err := m.database.QueryRowContext(ctx, `SELECT COALESCE(SUM(retained_bytes), 0) FROM session_output_views WHERE session_id = ?`, view.SessionID).Scan(&used); err != nil {
		return err
	}
	if used > m.maxSessionBytes {
		return fmt.Errorf("%w: %d > %d", ErrQuotaExceeded, used, m.maxSessionBytes)
	}
	return nil
}

func (m *Manager) materializeViewLocked(ctx context.Context, view View, outputDir string) error {
	parsedResult, isResult := scratch.ParseResultOutputRel(view.RelPath)
	parsedReach, isReach := scratch.ParseReachOutputRel(view.RelPath)
	parsedLive, isLive := scratch.ParseLiveOutputRel(view.RelPath)
	if !isResult && !isReach && !isLive {
		return fmt.Errorf("%w: invalid view path %q", ErrOutputViewUnavailable, view.RelPath)
	}
	hostDataDir := project.HostDataDir(m.dataDir, view.ProjectID)
	blobPath := tooloutput.DiskPath(hostDataDir, view.BlobRelPath)

	// Pin the retained blob against concurrent GC while reading and verifying.
	releasePin := bloblifecycle.AcquirePublication(m.dataDir)
	spool, err := readVerifiedBlobToSpool(ctx, blobPath, view.BlobRelPath, view.BlobSHA256, view.RetainedBytes)
	releasePin()
	if err != nil {
		return err
	}
	defer func() { _ = spool.Close() }()

	reader, err := spool.Reader()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOutputViewUnavailable, err)
	}
	switch {
	case isReach:
		if err := scratch.PublishReachOutput(outputDir, parsedReach, reader); err != nil {
			return fmt.Errorf("%w: %w", ErrOutputViewUnavailable, err)
		}
	case isLive:
		if err := scratch.PublishLiveOutputFile(outputDir, parsedLive, reader); err != nil {
			return fmt.Errorf("%w: %w", ErrOutputViewUnavailable, err)
		}
	default:
		if err := scratch.PublishResultOutput(outputDir, parsedResult, reader); err != nil {
			return fmt.Errorf("%w: %w", ErrOutputViewUnavailable, err)
		}
	}
	// Do not enroll the newly materialized file unverified; clear any stale
	// entry so the next read verifies its canonical digest before caching.
	m.deleteCachedStat(view.SessionID, view.RelPath)
	return nil
}

func readVerifiedBlobToSpool(ctx context.Context, blobPath, blobRelPath, expectedSHA string, expectedBytes int64) (*scratch.ByteSpool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open(blobPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: backing blob missing", ErrOutputViewUnavailable)
		}
		return nil, fmt.Errorf("%w: open backing blob: %w", ErrOutputViewUnavailable, err)
	}
	defer func() { _ = f.Close() }()

	var src io.Reader = f
	if tooloutput.IsBlobstoreCompressedRel(blobRelPath) {
		dec, err := zstdcodec.NewStreamDecoder(f)
		if err != nil {
			return nil, fmt.Errorf("%w: decode backing blob: %w", ErrOutputViewUnavailable, err)
		}
		defer dec.Close()
		src = dec
	}

	spool, err := scratch.NewByteSpool()
	if err != nil {
		return nil, fmt.Errorf("%w: stage spool: %w", ErrOutputViewUnavailable, err)
	}
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(spool, hasher), io.LimitReader(src, expectedBytes+1))
	if err != nil {
		_ = spool.Close()
		return nil, fmt.Errorf("%w: read backing blob: %w", ErrOutputViewUnavailable, err)
	}
	if n != expectedBytes {
		_ = spool.Close()
		return nil, fmt.Errorf("%w: backing blob size %d differs from retained %d", ErrOutputViewUnavailable, n, expectedBytes)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		_ = spool.Close()
		return nil, fmt.Errorf("%w: backing blob digest mismatch", ErrOutputViewUnavailable)
	}
	return spool, nil
}

func (m *Manager) removeTamperedDerived(view View, outputDir string) error {
	m.deleteCachedStat(view.SessionID, view.RelPath)
	return m.removeDerivedFiles(view, outputDir)
}

func (m *Manager) removeDerivedFiles(view View, outputDir string) error {
	if _, isReach := scratch.ParseReachOutputRel(view.RelPath); isReach {
		return scratch.RemoveReachOutput(outputDir, view.HostID)
	}
	if parsedLive, isLive := scratch.ParseLiveOutputRel(view.RelPath); isLive {
		return scratch.RemoveLiveOutputFile(outputDir, parsedLive)
	}
	return scratch.RemoveResultOutput(outputDir, view.HostID)
}

func (m *Manager) lookupByRelPath(ctx context.Context, sessionID, relPath string) (View, bool, error) {
	var v View
	var complete int
	err := m.database.QueryRowContext(ctx, `
		SELECT host_id, session_id, project_id, occurrence_key, rel_path, blob_rel_path,
		       blob_sha256, representation, complete, retained_bytes, original_bytes, origin
		FROM session_output_views
		WHERE session_id = ? AND rel_path = ?`, sessionID, relPath).Scan(
		&v.HostID, &v.SessionID, &v.ProjectID, &v.OccurrenceKey, &v.RelPath, &v.BlobRelPath,
		&v.BlobSHA256, &v.Representation, &complete, &v.RetainedBytes, &v.OriginalBytes, &v.Origin,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return View{}, false, nil
	}
	if err != nil {
		return View{}, false, err
	}
	v.Complete = complete != 0
	v.OutputPath = "@output/" + v.RelPath
	return v, true, nil
}

func (m *Manager) listSessionViews(ctx context.Context, sessionID string) ([]View, error) {
	rows, err := m.database.QueryContext(ctx, `
		SELECT host_id, session_id, project_id, occurrence_key, rel_path, blob_rel_path,
		       blob_sha256, representation, complete, retained_bytes, original_bytes, origin
		FROM session_output_views
		WHERE session_id = ?
		ORDER BY host_id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanViews(rows)
}

func (m *Manager) matchesCanonicalCached(view View, outputDir string) bool {
	root, err := fseffect.OpenReadRoot(outputDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	f, parentID, err := root.OpenCanonicalFile(view.RelPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || info.Size() != view.RetainedBytes {
		return false
	}
	return m.matchesCachedInfo(view.SessionID, view.RelPath, view.BlobSHA256+"|"+parentID, info)
}

func (m *Manager) verifyCanonicalResultView(view View, outputDir string, alwaysVerifyDigest bool) bool {
	root, err := fseffect.OpenReadRoot(outputDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	f, parentID, err := root.OpenCanonicalFile(view.RelPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || info.Size() != view.RetainedBytes {
		return false
	}
	cacheKey := view.BlobSHA256 + "|" + parentID
	if !alwaysVerifyDigest && m.matchesCachedInfo(view.SessionID, view.RelPath, cacheKey, info) {
		return true
	}
	digest, err := hashOpenedRegularFile(f)
	if err != nil || digest != view.BlobSHA256 {
		return false
	}
	m.recordCachedStat(view.SessionID, view.RelPath, cacheKey, info)
	return true
}

func (m *Manager) matchesCachedInfo(sessionID, relPath, sha string, info os.FileInfo) bool {
	return m.verified.Matches(sessionID, relPath, sha, info)
}

func (m *Manager) recordCachedStat(sessionID, relPath, sha string, info os.FileInfo) {
	m.verified.Record(sessionID, relPath, sha, info)
}

func (m *Manager) deleteCachedStat(sessionID, relPath string) {
	m.verified.Delete(sessionID, relPath)
}

func (m *Manager) lockView(sessionID, relPath string) func() {
	key := sessionID + "\x00" + relPath
	m.lockMu.Lock()
	entry := m.locks[key]
	if entry == nil {
		entry = &refLock{}
		m.locks[key] = entry
	}
	entry.users++
	m.lockMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		m.lockMu.Lock()
		entry.users--
		if entry.users == 0 && m.locks[key] == entry {
			delete(m.locks, key)
		}
		m.lockMu.Unlock()
	}
}

func hashOpenedRegularFile(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
