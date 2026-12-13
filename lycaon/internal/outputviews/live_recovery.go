package outputviews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// MaxSessionBytes returns the configured per-session output view quota.
func (m *Manager) MaxSessionBytes() int64 {
	if m == nil {
		return DefaultMaxSessionOutputBytes
	}
	return m.maxSessionBytes
}

// RetainLiveEnded persists finalized screened job or terminal output files in
// the existing blobstore and commits durable rows in session_output_views so
// ended views survive restart and can be verified/repaired.
func (m *Manager) RetainLiveEnded(ctx context.Context, req bgprocess.LiveEndedRetention) error {
	if m == nil || m.database == nil || m.dataDir == "" {
		return nil
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	req.HostID = strings.TrimSpace(req.HostID)
	if req.SessionID == "" || req.ProjectID == "" || req.HostID == "" {
		return fmt.Errorf("%w: incomplete live ended retention request", ErrOutputViewUnavailable)
	}
	hostDataDir := project.HostDataDir(m.dataDir, req.ProjectID)
	store := blobstore.Store{Root: hostDataDir}
	bound := bytebound.Materialization(tooloutput.DefaultMaxSpillFileBytes)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	releasePin := bloblifecycle.AcquirePublication(m.dataDir)
	defer releasePin()

	for _, f := range req.Files {
		liveFile := scratch.LiveOutputFile{Subdir: req.Subdir, HostID: req.HostID, Leaf: f.Leaf}
		relPath, err := liveFile.Path()
		if err != nil {
			return err
		}
		rep := f.Representation
		if rep != "json" {
			rep = "text"
		}
		shaHex := f.SHA256
		if len(shaHex) != 64 {
			sum := sha256.Sum256(f.Content)
			shaHex = hex.EncodeToString(sum[:])
		}
		blobRel := tooloutput.ToolOutputSpillRelPath(string(f.Content))
		if _, err := store.PutAt(ctx, blobRel, bytes.NewReader(f.Content), bound); err != nil {
			return fmt.Errorf("%w: retain live ended blob: %w", ErrOutputViewUnavailable, err)
		}
		completeInt := 0
		if f.Complete {
			completeInt = 1
		}
		occKey := "live:" + req.Subdir + ":" + req.HostID + ":" + f.Leaf
		rowID := uuid.NewString()
		_, err = m.database.ExecContext(ctx, `
			INSERT INTO session_output_views (
				host_id, session_id, project_id, occurrence_key, tool_name, tool_call_id,
				rel_path, blob_rel_path, blob_sha256, representation, complete,
				retained_bytes, original_bytes, origin, materialized, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)
			ON CONFLICT(session_id, occurrence_key) DO UPDATE SET
				blob_rel_path = excluded.blob_rel_path,
				blob_sha256 = excluded.blob_sha256,
				representation = excluded.representation,
				complete = excluded.complete,
				retained_bytes = excluded.retained_bytes,
				original_bytes = excluded.original_bytes,
				materialized = 1`,
			rowID, req.SessionID, req.ProjectID, occKey, req.ToolName, req.ToolCall,
			relPath, blobRel, shaHex, rep, completeInt,
			int64(len(f.Content)), int64(len(f.Content)), "live_"+req.Subdir, now,
		)
		if err != nil {
			return err
		}
		m.deleteCachedStat(req.SessionID, relPath)
	}
	return nil
}

// RecoverInterruptedLiveViews scans @output/jobs and @output/terminals for any
// status.json still marked "live" after a sidecar restart and atomically updates
// it to report honest interruption/loss while preserving last available data.
func (m *Manager) RecoverInterruptedLiveViews(ctx context.Context, sessionID, outputDir string) error {
	if strings.TrimSpace(outputDir) == "" {
		return nil
	}
	for _, subdir := range []string{scratch.JobOutputsSubdir, scratch.TerminalOutputsSubdir} {
		if err := ctx.Err(); err != nil {
			return err
		}
		dirPath := filepath.Join(outputDir, subdir)
		entries, err := os.ReadDir(dirPath)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			hostID := entry.Name()
			statusFile := scratch.LiveOutputFile{Subdir: subdir, HostID: hostID, Leaf: "status.json"}
			rel, err := statusFile.Path()
			if err != nil {
				continue
			}
			abs := filepath.Join(outputDir, filepath.FromSlash(rel))
			raw, err := os.ReadFile(abs)
			if err != nil {
				continue
			}
			var status bgprocess.LiveOutputStatus
			if err := json.Unmarshal(raw, &status); err != nil {
				continue
			}
			if status.State != "live" && !status.Running {
				continue
			}
			status.Generation++
			status.State = "ended"
			status.Running = false
			status.Interrupted = true
			if status.TerminationReason == "" {
				status.TerminationReason = "interrupted_by_restart"
			}
			status.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
			encoded, err := json.MarshalIndent(status, "", "  ")
			if err != nil {
				continue
			}
			encoded = append(encoded, '\n')
			if err := scratch.PublishLiveOutputFile(outputDir, statusFile, bytes.NewReader(encoded)); err != nil {
				return err
			}
			if m != nil {
				m.deleteCachedStat(sessionID, rel)
			}
		}
	}
	return nil
}
