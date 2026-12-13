package command

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scratch"
)

// RecoverProgramPublications replays sealed output publication after restart.
func (r *ProgramRuntime) RecoverProgramPublications(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	const batchSize = 64
	var after string
	for {
		keys, err := r.Provenance.ListRecoverableProgramPublications(ctx, after, batchSize)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := r.recoverProgramPublication(ctx, key, outputDir); err != nil {
				slog.WarnContext(ctx, "command output publication remains pending", "program_id", key.ProgramID, "error", err)
			}
			after = key.ProgramID
		}
		if len(keys) < batchSize {
			return nil
		}
	}
}

func (r *ProgramRuntime) recoverProgramPublication(ctx context.Context, key evidence.ProgramPublicationKey, outputDir func(context.Context, string) (string, error)) error {
	if err := r.Provenance.CommitProgramPublication(ctx, key.SessionID, key.ProgramID); err != nil {
		return err
	}
	dir, err := outputDir(ctx, key.SessionID)
	if err != nil {
		return err
	}
	outputs, err := r.sessionOutputs(ctx, key.SessionID)
	if err != nil {
		return err
	}
	if err := r.materializeProgramOutputs(ctx, outputs, key.SessionID, key.ProgramID, dir); err != nil {
		return err
	}
	return r.Provenance.MarkProgramPublicationMaterialized(ctx, key.SessionID, key.ProgramID)
}

func (r *ProgramRuntime) materializeProgramOutputs(ctx context.Context, outputs *invocation.ProgramOutputRetention, session, program, outputDir string) error {
	var after string
	for {
		files, err := r.Recorder.ProgramOutputPublicationFiles(ctx, session, program, after)
		if err != nil || len(files) == 0 {
			return err
		}
		for _, file := range files {
			body, err := outputs.Open(ctx, session, program, file.Reference)
			if err != nil {
				return err
			}
			output := scratch.CommandOutput{ProgramID: program, ExecutionID: file.ExecutionID, Stream: file.Stream}
			publishErr := scratch.PublishCommandOutput(outputDir, output, body.Reader)
			if err := errors.Join(publishErr, body.Reader.Close()); err != nil {
				return err
			}
			after = file.ID
		}
	}
}

// RepairCommandOutputView verifies one existing command stream view under
// outputDir and repairs it from durable retention if missing or tampered.
func (r *ProgramRuntime) RepairCommandOutputView(ctx context.Context, sessionID, outputDir, relPath string) error {
	if r == nil || r.Recorder == nil || sessionID == "" || outputDir == "" {
		return nil
	}
	parsed, ok := parseCommandOutputRel(relPath)
	if !ok {
		return nil
	}
	file, found, err := r.Recorder.LookupProgramOutputFile(ctx, sessionID, parsed.ProgramID, parsed.ExecutionID, parsed.Stream)
	if err != nil || !found {
		return err
	}
	return r.verifyAndRepairCommandFile(ctx, sessionID, outputDir, file, true)
}

// EnsureCommandOutputViews verifies and repairs missing or damaged command
// stream views for sessionID before handing outputDir to a command or guest.
// Unchanged files matching the in-memory verified stat cache are skipped
// without rehashing or rewriting.
func (r *ProgramRuntime) EnsureCommandOutputViews(ctx context.Context, sessionID, outputDir string) error {
	if r == nil || r.Recorder == nil || sessionID == "" || outputDir == "" {
		return nil
	}
	var after string
	for {
		files, err := r.Recorder.SessionProgramOutputFiles(ctx, sessionID, after)
		if err != nil || len(files) == 0 {
			return err
		}
		for _, file := range files {
			after = file.ID
			if err := r.verifyAndRepairCommandFile(ctx, sessionID, outputDir, file, false); err != nil {
				slog.WarnContext(ctx, "command output view repair unavailable", "session_id", sessionID, "program_id", file.ProgramID, "stream", file.Stream, "error", err)
			}
		}
	}
}

// CommandOutputRepairStats returns the cumulative digest-hash and repair counts
// observed by this ProgramRuntime (for bounded-work verification).
func (r *ProgramRuntime) CommandOutputRepairStats() (hashes, repairs int64) {
	if r == nil {
		return 0, 0
	}
	return r.cmdVerifyHashes.Load(), r.cmdVerifyRepairs.Load()
}

type verifiedCmdOutputStat struct {
	key    cmdOutputStatKey
	blobID string
}

func (r *ProgramRuntime) matchesCachedCmdOutput(sessionID, rel, blobID string, info os.FileInfo) bool {
	if blobID == "" {
		return false
	}
	key, ok := cmdOutputStatKeyFromInfo(info)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	sess := r.verifiedCmdOutputs[sessionID]
	if sess == nil {
		return false
	}
	cached, exists := sess[rel]
	return exists && cached.blobID == blobID && cached.key == key
}

func (r *ProgramRuntime) recordCachedCmdOutput(sessionID, rel, blobID string, info os.FileInfo) {
	if blobID == "" {
		return
	}
	key, ok := cmdOutputStatKeyFromInfo(info)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.verifiedCmdOutputs == nil {
		r.verifiedCmdOutputs = make(map[string]map[string]verifiedCmdOutputStat)
	}
	if r.verifiedCmdOutputs[sessionID] == nil {
		r.verifiedCmdOutputs[sessionID] = make(map[string]verifiedCmdOutputStat)
	}
	r.verifiedCmdOutputs[sessionID][rel] = verifiedCmdOutputStat{key: key, blobID: blobID}
}

func (r *ProgramRuntime) verifyAndRepairCommandFile(ctx context.Context, sessionID, outputDir string, file invocation.ProgramOutputPublicationFile, alwaysVerifyDigest bool) error {
	output := scratch.CommandOutput{ProgramID: file.ProgramID, ExecutionID: file.ExecutionID, Stream: file.Stream}
	rel, err := output.Path()
	if err != nil {
		return err
	}
	abs := filepath.Join(outputDir, filepath.FromSlash(rel))
	if file.Blob.ID != "" {
		if info, statErr := os.Lstat(abs); statErr == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0o444 && info.Size() == file.Blob.Size {
			if !alwaysVerifyDigest && r.matchesCachedCmdOutput(sessionID, rel, file.Blob.ID, info) {
				return nil
			}
			r.cmdVerifyHashes.Add(1)
			if digest, hashErr := hashFileSHA256(abs); hashErr == nil && file.Blob.MatchesContentDigest(digest) {
				r.recordCachedCmdOutput(sessionID, rel, file.Blob.ID, info)
				return nil
			}
		}
	}
	outputs, err := r.sessionOutputs(ctx, sessionID)
	if err != nil {
		return err
	}
	body, err := outputs.Open(ctx, sessionID, file.ProgramID, file.Reference)
	if err != nil {
		return err
	}
	r.cmdVerifyRepairs.Add(1)
	publishErr := scratch.PublishCommandOutput(outputDir, output, body.Reader)
	if err := errors.Join(publishErr, body.Reader.Close()); err != nil {
		return err
	}
	if file.Blob.ID != "" {
		if info, statErr := os.Lstat(abs); statErr == nil {
			r.recordCachedCmdOutput(sessionID, rel, file.Blob.ID, info)
		}
	}
	return nil
}

func parseCommandOutputRel(rel string) (scratch.CommandOutput, bool) {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == "" || strings.HasPrefix(rel, scratch.ResultOutputsSubdir+"/") {
		return scratch.CommandOutput{}, false
	}
	var prog, execID, leaf string
	if strings.Contains(rel, "/") {
		p, rest, ok := strings.Cut(rel, "/")
		if !ok || strings.Contains(rest, "/") {
			return scratch.CommandOutput{}, false
		}
		prog = p
		leaf = rest
	} else {
		leaf = rel
	}
	var stream string
	switch {
	case strings.HasSuffix(leaf, ".stdout"):
		stream = "stdout"
		leaf = strings.TrimSuffix(leaf, ".stdout")
	case strings.HasSuffix(leaf, ".stderr"):
		stream = "stderr"
		leaf = strings.TrimSuffix(leaf, ".stderr")
	default:
		return scratch.CommandOutput{}, false
	}
	if prog == "" {
		prog = leaf
	} else {
		execID = leaf
	}
	out := scratch.CommandOutput{ProgramID: prog, ExecutionID: execID, Stream: stream}
	if _, err := out.Path(); err != nil {
		return scratch.CommandOutput{}, false
	}
	return out, true
}

func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
