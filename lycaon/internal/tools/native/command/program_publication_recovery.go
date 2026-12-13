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
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scratch"
)

// commandOutputRecovery owns command stream view recovery, verification, and
// bounded unchanged-file stat caching across a ProgramRuntime.
type commandOutputRecovery struct {
	mu      sync.Mutex
	cache   *scratch.BoundedStatCache
	hashes  atomic.Int64
	repairs atomic.Int64
}

// RecoverProgramPublications replays sealed output publication after restart.
func (r *ProgramRuntime) RecoverProgramPublications(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	return r.outputRecovery.recoverAll(ctx, r, outputDir)
}

// RepairCommandOutputView verifies one existing command stream view under
// outputDir and repairs it from durable retention if missing or tampered.
func (r *ProgramRuntime) RepairCommandOutputView(ctx context.Context, sessionID, outputDir, relPath string) error {
	if r == nil {
		return nil
	}
	return r.outputRecovery.repairView(ctx, r, sessionID, outputDir, relPath)
}

// EnsureCommandOutputViews verifies and repairs missing or damaged command
// stream views for sessionID before handing outputDir to a command or guest.
func (r *ProgramRuntime) EnsureCommandOutputViews(ctx context.Context, sessionID, outputDir string) error {
	if r == nil {
		return nil
	}
	return r.outputRecovery.ensureViews(ctx, r, sessionID, outputDir)
}

// CommandOutputRepairStats returns the cumulative digest-hash and repair counts
// observed by this ProgramRuntime (for bounded-work verification).
func (r *ProgramRuntime) CommandOutputRepairStats() (hashes, repairs int64) {
	if r == nil {
		return 0, 0
	}
	return r.outputRecovery.hashes.Load(), r.outputRecovery.repairs.Load()
}

// ForgetCommandOutputCache retires cached stat entries for sessionID on session disposal.
func (r *ProgramRuntime) ForgetCommandOutputCache(sessionID string) {
	if r == nil {
		return
	}
	r.outputRecovery.forgetSession(sessionID)
}

func (c *commandOutputRecovery) recoverAll(ctx context.Context, r *ProgramRuntime, outputDir func(context.Context, string) (string, error)) error {
	const batchSize = 64
	var after string
	for {
		keys, err := r.Provenance.ListRecoverableProgramPublications(ctx, after, batchSize)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := c.recoverOne(ctx, r, key, outputDir); err != nil {
				slog.WarnContext(ctx, "command output publication remains pending", "program_id", key.ProgramID, "error", err)
			}
			after = key.ProgramID
		}
		if len(keys) < batchSize {
			return nil
		}
	}
}

func (c *commandOutputRecovery) recoverOne(ctx context.Context, r *ProgramRuntime, key evidence.ProgramPublicationKey, outputDir func(context.Context, string) (string, error)) error {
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
	if err := c.materialize(ctx, r, outputs, key.SessionID, key.ProgramID, dir); err != nil {
		return err
	}
	return r.Provenance.MarkProgramPublicationMaterialized(ctx, key.SessionID, key.ProgramID)
}

func (c *commandOutputRecovery) materialize(ctx context.Context, r *ProgramRuntime, outputs *invocation.ProgramOutputRetention, session, program, outputDir string) error {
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

func (c *commandOutputRecovery) repairView(ctx context.Context, r *ProgramRuntime, sessionID, outputDir, relPath string) error {
	if r.Recorder == nil || sessionID == "" || outputDir == "" {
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
	return c.verifyAndRepairFile(ctx, r, sessionID, outputDir, file, true)
}

func (c *commandOutputRecovery) ensureViews(ctx context.Context, r *ProgramRuntime, sessionID, outputDir string) error {
	if r.Recorder == nil || sessionID == "" || outputDir == "" {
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
			if err := c.verifyAndRepairFile(ctx, r, sessionID, outputDir, file, false); err != nil {
				slog.WarnContext(ctx, "command output view repair unavailable", "session_id", sessionID, "program_id", file.ProgramID, "stream", file.Stream, "error", err)
			}
		}
	}
}

func (c *commandOutputRecovery) forgetSession(sessionID string) {
	c.mu.Lock()
	cache := c.cache
	c.mu.Unlock()
	cache.ForgetSession(sessionID)
}

func (c *commandOutputRecovery) statCache() *scratch.BoundedStatCache {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = scratch.NewBoundedStatCache()
	}
	return c.cache
}

func (c *commandOutputRecovery) verifyAndRepairFile(ctx context.Context, r *ProgramRuntime, sessionID, outputDir string, file invocation.ProgramOutputPublicationFile, alwaysVerifyDigest bool) error {
	output := scratch.CommandOutput{ProgramID: file.ProgramID, ExecutionID: file.ExecutionID, Stream: file.Stream}
	rel, err := output.Path()
	if err != nil {
		return err
	}
	if file.Blob.ID != "" && c.verifyCanonicalFile(sessionID, outputDir, rel, file, alwaysVerifyDigest) {
		return nil
	}
	outputs, err := r.sessionOutputs(ctx, sessionID)
	if err != nil {
		return err
	}
	body, err := outputs.Open(ctx, sessionID, file.ProgramID, file.Reference)
	if err != nil {
		return err
	}
	c.repairs.Add(1)
	publishErr := scratch.PublishCommandOutput(outputDir, output, body.Reader)
	if err := errors.Join(publishErr, body.Reader.Close()); err != nil {
		return err
	}
	if file.Blob.ID != "" {
		c.recordCanonicalFile(sessionID, outputDir, rel, file)
	}
	return nil
}

// verifyCanonicalFile opens rel under outputDir without following links at any
// component, verifies regular-file mode/size/parent-identity against the open
// descriptor, and hashes that exact descriptor on cache miss.
func (c *commandOutputRecovery) verifyCanonicalFile(sessionID, outputDir, rel string, file invocation.ProgramOutputPublicationFile, alwaysVerifyDigest bool) bool {
	root, err := fseffect.OpenReadRoot(outputDir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	f, parentID, err := root.OpenCanonicalFile(rel)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || info.Size() != file.Blob.Size {
		return false
	}
	cacheKey := file.Blob.ID + "|" + parentID
	if !alwaysVerifyDigest && c.statCache().Matches(sessionID, rel, cacheKey, info) {
		return true
	}
	c.hashes.Add(1)
	digest, err := hashOpenedFileSHA256(f)
	if err != nil || !file.Blob.MatchesContentDigest(digest) {
		return false
	}
	c.statCache().Record(sessionID, rel, cacheKey, info)
	return true
}

func (c *commandOutputRecovery) recordCanonicalFile(sessionID, outputDir, rel string, file invocation.ProgramOutputPublicationFile) {
	root, err := fseffect.OpenReadRoot(outputDir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	f, parentID, err := root.OpenCanonicalFile(rel)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o444 || info.Size() != file.Blob.Size {
		return
	}
	c.statCache().Record(sessionID, rel, file.Blob.ID+"|"+parentID, info)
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

func hashOpenedFileSHA256(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
