package outputviews

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// VerifyAndRepairView verifies that relPath under outputDir belongs to
// sessionID, matches its durable digest, and is read-only. A file that is
// missing, made way or was tampered with comes back from its stored copy.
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
	_, isLive := scratch.ParseLiveOutputRel(relPath)
	if isResult || isReach || isLive {
		err := m.presentView(ctx, sessionID, outputDir, relPath, true)
		if isLive && errors.Is(err, ErrOutputViewNotFound) {
			// The files of a running job get rows when it ends.
			return nil
		}
		return err
	}
	if repairer := m.commandRepairer(); repairer != nil {
		return repairer.RepairCommandOutputView(ctx, sessionID, outputDir, relPath)
	}
	return nil
}

func (m *Manager) presentView(ctx context.Context, sessionID, outputDir, relPath string, reread bool) error {
	if sessionID == "" || outputDir == "" {
		return ErrOutputViewUnavailable
	}
	space, unlock := m.lockSpace(sessionID)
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
	if m.intact(view, outputDir, reread) {
		if view.Placement == PlacementPresent {
			if !reread {
				return nil
			}
			// A file in use is the last to make way.
			return m.setPlacement(ctx, view, PlacementPresent)
		}
		if err := m.makeRoomLocked(ctx, space, sessionID, outputDir, view.HostID, view.RetainedBytes); err != nil {
			return err
		}
		return m.setPlacement(ctx, view, PlacementPresent)
	}
	if err := m.placeLocked(ctx, space, view, outputDir); err != nil {
		if errors.Is(err, ErrOutputViewNotFound) {
			return err
		}
		return errors.Join(err, m.withdrawFileLocked(context.WithoutCancel(ctx), view, outputDir))
	}
	return nil
}

// withdrawFileLocked leaves no file behind that could not be verified.
func (m *Manager) withdrawFileLocked(ctx context.Context, view View, outputDir string) error {
	if err := m.removeTamperedDerived(view, outputDir); err != nil {
		return err
	}
	return m.setPlacement(ctx, view, PlacementMadeWay)
}

// EnsureSessionViews withdraws the reach lists the session may no longer read,
// before a program can open outputDir. An unchanged file is not hashed again.
func (m *Manager) EnsureSessionViews(ctx context.Context, sessionID, outputDir string) error {
	if m == nil || m.database == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	outputDir = strings.TrimSpace(outputDir)
	if sessionID == "" || outputDir == "" {
		return nil
	}
	views, err := m.listViews(ctx, `session_id = ? AND origin = '`+OriginReach+`' AND placement <> 'made_way' ORDER BY host_id`, sessionID)
	if err != nil {
		return err
	}
	for _, view := range views {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := m.presentView(ctx, sessionID, outputDir, view.RelPath, false)
		if err == nil || errors.Is(err, ErrOutputViewNotFound) {
			continue
		}
		if errors.Is(err, ErrOutputViewUnavailable) && fileAbsent(view, outputDir) {
			continue
		}
		return err
	}
	if repairer := m.commandRepairer(); repairer != nil {
		return repairer.EnsureCommandOutputViews(ctx, sessionID, outputDir)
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
		if ctx.Err() != nil {
			return err
		}
		return &LostOutputError{ToolName: view.ToolName, ToolCallID: view.ToolCallID, Err: err}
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
	m.verified.Forget(view.SessionID, view.RelPath)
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

func fileAbsent(view View, outputDir string) bool {
	_, err := os.Lstat(filepath.Join(outputDir, filepath.FromSlash(view.RelPath)))
	return errors.Is(err, fs.ErrNotExist)
}

func (m *Manager) removeTamperedDerived(view View, outputDir string) error {
	m.verified.Forget(view.SessionID, view.RelPath)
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
	return foundView(scanView(m.database.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM session_output_views
		WHERE session_id = ? AND rel_path = ?`, sessionID, relPath).Scan))
}

func (m *Manager) intact(view View, outputDir string, reread bool) bool {
	return m.verified.Intact(scratch.StoredFile{
		SessionID: view.SessionID, OutputDir: outputDir, Rel: view.RelPath,
		Content: view.BlobSHA256, Size: view.RetainedBytes,
		Matches: func(digest string) bool { return digest == view.BlobSHA256 },
	}, reread)
}
