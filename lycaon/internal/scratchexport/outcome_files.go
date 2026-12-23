package scratchexport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
)

const (
	outcomeSubdir        = "outcomes"
	maxOutcomeRecordSize = 4 << 20
)

// MetaRootResolver returns the host-private export metadata root of a session.
type MetaRootResolver func(ctx context.Context, sessionID string) (string, error)

// FileOutcomes keeps each occurrence's terminal export outcome beside the
// session's publication intents. The first terminal outcome is immutable.
type FileOutcomes struct {
	MetaRoot MetaRootResolver
}

func outcomeRel(sessionID, invocationID string) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + invocationID))
	return outcomeSubdir + "/" + hex.EncodeToString(sum[:]) + ".json"
}

type outcomeFile struct {
	SessionID    string        `json:"session_id"`
	InvocationID string        `json:"invocation_id"`
	Outcome      ExportOutcome `json:"outcome"`
}

func (s FileOutcomes) root(ctx context.Context, sessionID string) (string, error) {
	if s.MetaRoot == nil {
		return "", fmt.Errorf("%w: export metadata root is not configured", ErrOutcomePersistence)
	}
	root, err := s.MetaRoot(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("%w: session export metadata root is unavailable", ErrOutcomePersistence)
	}
	return root, nil
}

// RecordExportOutcome persists outcome unless the occurrence already has one.
func (s FileOutcomes) RecordExportOutcome(ctx context.Context, sessionID, invocationID string, outcome ExportOutcome) error {
	sessionID, invocationID = strings.TrimSpace(sessionID), strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return fmt.Errorf("%w: session and invocation identity are required", ErrOutcomePersistence)
	}
	root, err := s.root(ctx, sessionID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(outcomeFile{SessionID: sessionID, InvocationID: invocationID, Outcome: outcome})
	if err != nil {
		return err
	}
	if len(raw) > maxOutcomeRecordSize {
		return fmt.Errorf("%w: export outcome exceeds %d bytes", ErrOutcomePersistence, maxOutcomeRecordSize)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location:  fseffect.Location{Root: root, Rel: filepath.FromSlash(outcomeRel(sessionID, invocationID))},
		Source:    bytes.NewReader(raw),
		Mode:      0o600,
		DirMode:   0o700,
		NoReplace: true,
	})
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	return nil
}

// LookupExportOutcome returns the recorded outcome for one occurrence.
func (s FileOutcomes) LookupExportOutcome(ctx context.Context, sessionID, invocationID string) (ExportOutcome, bool, error) {
	sessionID, invocationID = strings.TrimSpace(sessionID), strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return ExportOutcome{}, false, nil
	}
	rootPath, err := s.root(ctx, sessionID)
	if err != nil {
		return ExportOutcome{}, false, err
	}
	root, err := fseffect.OpenReadRoot(rootPath)
	if errors.Is(err, fs.ErrNotExist) {
		return ExportOutcome{}, false, nil
	}
	if err != nil {
		return ExportOutcome{}, false, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.FromSlash(outcomeRel(sessionID, invocationID)))
	if errors.Is(err, fs.ErrNotExist) {
		return ExportOutcome{}, false, nil
	}
	if err != nil {
		return ExportOutcome{}, false, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxOutcomeRecordSize+1))
	if err != nil {
		return ExportOutcome{}, false, err
	}
	var rec outcomeFile
	if len(raw) > maxOutcomeRecordSize || json.Unmarshal(raw, &rec) != nil || rec.SessionID != sessionID || rec.InvocationID != invocationID {
		return ExportOutcome{}, false, fmt.Errorf("%w: recorded export outcome is unreadable", ErrOutcomePersistence)
	}
	return rec.Outcome, true, nil
}
