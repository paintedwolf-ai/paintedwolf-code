package outputviews

import (
	"bytes"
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

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// RetainLiveEnded turns the final files of a job or terminal into rows, and
// its reservation with them, in one step.
func (m *Manager) RetainLiveEnded(ctx context.Context, req bgprocess.LiveEndedRetention) error {
	if m == nil || m.database == nil || m.dataDir == "" {
		return nil
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.HostID = strings.TrimSpace(req.HostID)
	if req.SessionID == "" || req.ProjectID == "" || req.HostID == "" || strings.TrimSpace(req.OutputDir) == "" {
		return fmt.Errorf("%w: incomplete live ended retention request", ErrOutputViewUnavailable)
	}
	space, unlock := m.lockSpace(req.SessionID)
	defer unlock()
	return m.retainLiveLocked(ctx, space, req)
}

func (m *Manager) retainLiveLocked(ctx context.Context, space *sessionSpace, req bgprocess.LiveEndedRetention) error {
	replaced, err := m.commitLiveRows(ctx, space.runningBytes(req.HostID), req)
	if err != nil {
		return err
	}
	delete(space.running, req.HostID)
	m.afterCommitLocked(ctx, req.SessionID, req.OutputDir)
	m.reclaimTexts(context.WithoutCancel(ctx), req.ProjectID, replaced...)
	return nil
}

// commitLiveRows returns the texts that the job's earlier rows named.
func (m *Manager) commitLiveRows(ctx context.Context, running int64, req bgprocess.LiveEndedRetention) (replaced []string, err error) {
	store := blobstore.Store{Root: project.HostDataDir(m.dataDir, req.ProjectID)}
	bound := bytebound.Materialization(tooloutput.DefaultMaxSpillFileBytes)
	releasePin := bloblifecycle.AcquirePublication(m.dataDir)
	defer releasePin()
	var total int64
	blobs := make([]string, len(req.Files))
	occurrences := make([]string, len(req.Files))
	for i, f := range req.Files {
		total += int64(len(f.Content))
		occurrences[i] = liveOccurrence(req.Subdir, req.HostID, f.Leaf)
		blobs[i] = tooloutput.ToolOutputSpillRelPath(string(f.Content))
		if _, err := store.PutAt(ctx, blobs[i], bytes.NewReader(f.Content), bound); err != nil {
			return nil, fmt.Errorf("%w: retain live ended blob: %w", ErrOutputViewUnavailable, err)
		}
	}

	tx, err := m.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.admitLocked(ctx, tx, req.SessionID, occurrences, running, total); err != nil {
		return nil, err
	}
	now := keptNow()
	for i, f := range req.Files {
		relPath, err := (scratch.LiveOutputFile{Subdir: req.Subdir, HostID: req.HostID, Leaf: f.Leaf}).Path()
		if err != nil {
			return nil, err
		}
		earlier, found, err := lookupByOccurrenceTx(ctx, tx, req.SessionID, occurrences[i])
		if err != nil {
			return nil, err
		}
		if found && earlier.BlobRelPath != blobs[i] {
			replaced = append(replaced, earlier.BlobRelPath)
		}
		rep := RepresentationText
		if Representation(f.Representation) == RepresentationJSON {
			rep = RepresentationJSON
		}
		size := int64(len(f.Content))
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_output_views (
				host_id, session_id, project_id, occurrence_key, tool_name,
				rel_path, blob_rel_path, blob_sha256, representation, complete,
				retained_bytes, original_bytes, origin, state, kept_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'present', ?)
			ON CONFLICT(session_id, occurrence_key) DO UPDATE SET
				blob_rel_path = excluded.blob_rel_path,
				blob_sha256 = excluded.blob_sha256,
				representation = excluded.representation,
				complete = excluded.complete,
				retained_bytes = excluded.retained_bytes,
				original_bytes = excluded.original_bytes,
				state = 'present',
				kept_at = excluded.kept_at`,
			uuid.NewString(), req.SessionID, req.ProjectID, occurrences[i], req.ToolName,
			relPath, blobs[i], contentSHA256(f.Content), rep, f.Complete,
			size, size, "live_"+req.Subdir, now,
		); err != nil {
			return nil, err
		}
		m.verified.Forget(req.SessionID, relPath)
	}
	return replaced, tx.Commit()
}

func liveOccurrence(subdir, hostID, leaf string) string {
	return "live:" + subdir + ":" + hostID + ":" + leaf
}

func contentSHA256(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// RecoverInterruptedLiveViews ends the jobs and terminals a restart
// interrupted: what they had written gets rows and an ended status.
func (m *Manager) RecoverInterruptedLiveViews(ctx context.Context, sessionID, outputDir string) error {
	if m == nil || m.database == nil || strings.TrimSpace(outputDir) == "" {
		return nil
	}
	var failed error
	for _, subdir := range []string{scratch.JobOutputsSubdir, scratch.TerminalOutputsSubdir} {
		entries, err := os.ReadDir(filepath.Join(outputDir, subdir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !entry.IsDir() {
				continue
			}
			job := bgprocess.LiveFiles{SessionID: sessionID, Subdir: subdir, HostID: entry.Name(), OutputDir: outputDir}
			if err := m.EndLive(ctx, job, "interrupted_by_restart"); err != nil {
				failed = errors.Join(failed, fmt.Errorf("end interrupted %s/%s: %w", subdir, job.HostID, err))
			}
		}
	}
	return failed
}

// EndLive keeps what an interrupted job had written. A job whose final files
// have rows is left as it is.
func (m *Manager) EndLive(ctx context.Context, job bgprocess.LiveFiles, reason string) error {
	space, unlock := m.lockSpace(job.SessionID)
	defer unlock()
	kept, err := m.listViews(ctx, `session_id = ? AND occurrence_key = ?`, job.SessionID, liveOccurrence(job.Subdir, job.HostID, bgprocess.LiveStatusLeaf))
	if err != nil {
		return err
	}
	if len(kept) > 0 {
		delete(space.running, job.HostID)
		status := kept[0]
		if status.State != StatePresent || m.intact(status, job.OutputDir, false) {
			return nil
		}
		// The rows were committed before the status file was replaced.
		return m.placeLocked(ctx, status, job.OutputDir)
	}
	var projectID string
	err = m.database.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, job.SessionID).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		// The deleted session takes its folder with it.
		delete(space.running, job.HostID)
		return nil
	}
	if err != nil {
		return err
	}
	ended, err := interruptedLiveFiles(job, reason)
	if err != nil || len(ended.Files) == 0 {
		return err
	}
	ended.ProjectID = projectID
	if err := m.retainLiveLocked(ctx, space, ended); err != nil {
		return err
	}
	status := ended.Files[len(ended.Files)-1]
	return scratch.PublishLiveOutputFile(job.OutputDir, scratch.LiveOutputFile{Subdir: job.Subdir, HostID: job.HostID, Leaf: status.Leaf}, bytes.NewReader(status.Content))
}

// interruptedLiveFiles reads the files on disk and puts an ended status last.
// A status that cannot be read is written anew from the files beside it.
func interruptedLiveFiles(job bgprocess.LiveFiles, reason string) (bgprocess.LiveEndedRetention, error) {
	ended := bgprocess.LiveEndedRetention{SessionID: job.SessionID, Subdir: job.Subdir, HostID: job.HostID, OutputDir: job.OutputDir}
	root, err := fseffect.OpenReadRoot(job.OutputDir)
	if err != nil {
		return ended, err
	}
	defer func() { _ = root.Close() }()
	rawStatus, found, err := readLiveLeaf(root, job, bgprocess.LiveStatusLeaf)
	if err != nil {
		return ended, err
	}
	status, readable := bgprocess.ParseLiveOutputStatus(rawStatus)
	if !readable {
		status = bgprocess.NewLiveOutputStatus(job)
	}
	files := map[string]bgprocess.LiveOutputFileMeta{}
	for _, leaf := range bgprocess.LiveDataLeaves(job.Subdir) {
		content, present, err := readLiveLeaf(root, job, leaf)
		if err != nil {
			return ended, err
		}
		if !present {
			continue
		}
		found = true
		sha := contentSHA256(content)
		meta := status.Files[leaf]
		// A file newer than the status that names it proves nothing complete.
		complete := meta.Complete && meta.SHA256 == sha
		rel, err := (scratch.LiveOutputFile{Subdir: job.Subdir, HostID: job.HostID, Leaf: leaf}).Path()
		if err != nil {
			return ended, err
		}
		files[leaf] = bgprocess.LiveOutputFileMeta{
			Path: "@output/" + rel, SHA256: sha, Bytes: int64(len(content)),
			Generation: status.Generation, Complete: complete, Truncated: !complete,
		}
		ended.Files = append(ended.Files, bgprocess.LiveEndedFile{Leaf: leaf, Representation: string(RepresentationText), Content: content, SHA256: sha, Complete: complete})
	}
	if !found {
		return ended, nil
	}
	encoded, err := status.Interrupt(files, reason)
	if err != nil {
		return ended, err
	}
	ended.Files = append(ended.Files, bgprocess.LiveEndedFile{
		Leaf: bgprocess.LiveStatusLeaf, Representation: string(RepresentationJSON), Content: encoded, SHA256: contentSHA256(encoded), Complete: true,
	})
	return ended, nil
}

func readLiveLeaf(root *fseffect.ReadRoot, job bgprocess.LiveFiles, leaf string) ([]byte, bool, error) {
	rel, err := (scratch.LiveOutputFile{Subdir: job.Subdir, HostID: job.HostID, Leaf: leaf}).Path()
	if err != nil {
		return nil, false, err
	}
	f, _, err := root.OpenCanonicalFile(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	content, err := io.ReadAll(io.LimitReader(f, tooloutput.DefaultMaxSpillFileBytes))
	return content, err == nil, err
}
