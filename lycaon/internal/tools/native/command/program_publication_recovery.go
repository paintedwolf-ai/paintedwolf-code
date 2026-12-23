package command

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scratch"
)

// commandOutputRecovery puts back damaged or missing command output files for a
// ProgramRuntime.
type commandOutputRecovery struct {
	once     sync.Once
	verified *scratch.VerifiedFiles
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

// ForgetCommandOutputCache drops what is known about the files of a deleted session.
func (r *ProgramRuntime) ForgetCommandOutputCache(sessionID string) {
	if r == nil {
		return
	}
	r.outputRecovery.forgetSession(sessionID)
}

func (c *commandOutputRecovery) recoverAll(ctx context.Context, r *ProgramRuntime, outputDir func(context.Context, string) (string, error)) error {
	const batchSize = 64
	var after string
	recovery := bootrecovery.Items{Kind: "command output"}
	for {
		keys, err := r.Provenance.ListRecoverableProgramPublications(ctx, after, batchSize)
		if err != nil {
			return errors.Join(recovery.Err(), err)
		}
		for _, key := range keys {
			if err := recovery.Settle(ctx, key.ProgramID, func(ctx context.Context) error { return c.recoverOne(ctx, r, key, outputDir) }); err != nil {
				return errors.Join(recovery.Err(), err)
			}
			after = key.ProgramID
		}
		if len(keys) < batchSize {
			return recovery.Err()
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
			output := scratch.CommandOutput{ProgramID: program, ExecutionID: file.ExecutionID, Stream: file.Stream}
			if err := c.publish(ctx, outputs, session, outputDir, output, file.Reference); err != nil {
				return err
			}
			after = file.ID
		}
	}
}

// publish writes one $output file from its retained, screened program output.
func (*commandOutputRecovery) publish(ctx context.Context, outputs *invocation.ProgramOutputRetention, session, outputDir string, output scratch.CommandOutput, reference string) error {
	body, err := outputs.Open(ctx, session, output.ProgramID, reference)
	if err != nil {
		return err
	}
	publishErr := scratch.PublishCommandOutput(outputDir, output, body.Reader)
	return errors.Join(publishErr, body.Reader.Close())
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
	c.verifiedFiles().ForgetSession(sessionID)
}

func (c *commandOutputRecovery) verifiedFiles() *scratch.VerifiedFiles {
	c.once.Do(func() { c.verified = scratch.NewVerifiedFiles() })
	return c.verified
}

func (c *commandOutputRecovery) verifyAndRepairFile(ctx context.Context, r *ProgramRuntime, sessionID, outputDir string, file invocation.ProgramOutputPublicationFile, reread bool) error {
	output := scratch.CommandOutput{ProgramID: file.ProgramID, ExecutionID: file.ExecutionID, Stream: file.Stream}
	rel, err := output.Path()
	if err != nil {
		return err
	}
	blob, err := file.Blob()
	if err != nil {
		return err
	}
	stored := scratch.StoredFile{
		SessionID: sessionID, OutputDir: outputDir, Rel: rel,
		Content: blob.ID, Size: blob.Size, Matches: blob.MatchesContentDigest,
	}
	if blob.ID != "" && c.verifiedFiles().Intact(stored, reread) {
		return nil
	}
	outputs, err := r.sessionOutputs(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := c.publish(ctx, outputs, sessionID, outputDir, output, file.Reference); err != nil {
		return err
	}
	c.verifiedFiles().Forget(sessionID, rel)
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
