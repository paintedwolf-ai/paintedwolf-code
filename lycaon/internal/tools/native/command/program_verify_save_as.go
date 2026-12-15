package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
)

const pendingVerifySaveAsSubdir = "pending-verify"

type pendingVerifySaveAsRecord struct {
	SessionID    string `json:"session_id"`
	InvocationID string `json:"invocation_id"`
	ProgramID    string `json:"program_id"`
	DestRel      string `json:"dest_rel"`
	ScratchDir   string `json:"scratch_dir"`
	MetaDir      string `json:"meta_dir"`
}

func pendingVerifyRecordRel(programID string) string {
	return pendingVerifySaveAsSubdir + "/" + programID + ".json"
}

// persistPendingVerifySaveAs writes the preflighted destination and original
// occurrence identity under host-owned metadata BEFORE a parked or backgrounded
// verify program relinquishes control, so live completion and restart recovery
// both settle write-once against the original authorized occurrence.
func (r *ProgramRuntime) persistPendingVerifySaveAs(run *programRun) error {
	if r == nil || run == nil || run.tool != "verify" {
		return nil
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return nil
	}
	metaDir := strings.TrimSpace(run.tc.Host.SessionScratchExportMetaDir)
	scratchDir := strings.TrimSpace(run.tc.Host.SessionScratchDir)
	sessionID := strings.TrimSpace(run.tc.Identity.SessionID)
	programID := strings.TrimSpace(run.root.Identity.ProgramID)
	invID := strings.TrimSpace(run.tc.Invocation.ID)
	if invID == "" {
		invID = strings.TrimSpace(run.parentReceipt)
	}
	if metaDir == "" || scratchDir == "" || sessionID == "" || programID == "" || invID == "" {
		return nil
	}
	rec := pendingVerifySaveAsRecord{
		SessionID:    sessionID,
		InvocationID: invID,
		ProgramID:    programID,
		DestRel:      destRel,
		ScratchDir:   scratchDir,
		MetaDir:      metaDir,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: metaDir, Rel: filepath.FromSlash(pendingVerifyRecordRel(programID))},
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

func (r *ProgramRuntime) settlePendingVerifySaveAs(ctx context.Context, run *programRun, settledRaw string) string {
	if r == nil || run == nil || run.tool != "verify" {
		return settledRaw
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return settledRaw
	}
	settleTC := run.tc
	if strings.TrimSpace(settleTC.Invocation.ID) == "" {
		settleTC.Invocation.ID = strings.TrimSpace(run.parentReceipt)
	}
	if settleTC.Host.ScratchExport == nil {
		settleTC.Host.ScratchExport = r.ScratchExport
	}
	// PreflightSaveAs already authorized this exact (session, invocation, destRel)
	// before the verify program started; allow settlement write for this occurrence.
	if settleTC.Host.AuthorizeScratchWrite == nil {
		settleTC.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
	}
	out := settleVerifyExportOnce(ctx, settleTC, destRel, settledRaw)
	if metaDir := strings.TrimSpace(settleTC.Host.SessionScratchExportMetaDir); metaDir != "" {
		_ = os.Remove(filepath.Join(metaDir, filepath.FromSlash(pendingVerifyRecordRel(run.root.Identity.ProgramID))))
	}
	return out
}

func (r *ProgramRuntime) settlePendingVerifySaveAsByProgramID(ctx context.Context, sessionID, programID, settledRaw string) string {
	if r == nil || r.ScratchExport == nil || r.ScratchExportDirs == nil {
		return settledRaw
	}
	scratchDir, metaDir, exists, err := r.ScratchExportDirs(ctx, sessionID)
	if err != nil || !exists || strings.TrimSpace(metaDir) == "" || strings.TrimSpace(scratchDir) == "" {
		return settledRaw
	}
	recPath := filepath.Join(metaDir, filepath.FromSlash(pendingVerifyRecordRel(programID)))
	raw, err := os.ReadFile(recPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return settledRaw
		}
		return settledRaw
	}
	var rec pendingVerifySaveAsRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return settledRaw
	}
	if rec.SessionID != strings.TrimSpace(sessionID) || rec.ProgramID != strings.TrimSpace(programID) || strings.TrimSpace(rec.DestRel) == "" {
		return settledRaw
	}
	settleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: rec.InvocationID},
		Identity:   tools.InvocationIdentity{SessionID: rec.SessionID},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               r.ScratchExport,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
	}
	out := settleVerifyExportOnce(ctx, settleTC, rec.DestRel, settledRaw)
	_ = os.Remove(recPath)
	return out
}

func settleVerifyExportOnce(ctx context.Context, settleTC tools.ToolContext, destRel, settledRaw string) string {
	svc := settleTC.Host.ScratchExport
	if svc == nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, scratchexport.ErrScratchUnavailable)
	}
	// 1. Check durable replay first (idempotent across duplicate delivery & restart).
	_, replayed, found, lookupErr := svc.LookupReplay(
		ctx,
		settleTC.Identity.SessionID,
		settleTC.Invocation.ID,
		settleTC.Host.SessionScratchDir,
		settleTC.Host.SessionScratchExportMetaDir,
		destRel,
		settleTC.Host.AuthorizeScratchWrite,
	)
	if lookupErr != nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, lookupErr)
	}
	if found {
		if body, fmtErr := tools.FormatReplayedSaveAs(&replayed); fmtErr == nil && strings.TrimSpace(body) != "" {
			return body
		}
	}
	// 2. Publish once with opaque/mixed custody; late publication failures are
	// attached visibly to settledRaw (never silently discarded!).
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyMixed,
		ExternalUntrusted: true,
		SourceTool:        "verify",
		ExactMappingValid: false,
	}
	meta := map[string]any{"tool": "verify"}
	if settleTC.Effects.Out != nil && settleTC.Effects.Out.SourceRun != nil {
		meta["verdict"] = settleTC.Effects.Out.SourceRun.Verdict
		meta["exit_code"] = settleTC.Effects.Out.SourceRun.ExitCode
	}
	out, err := tools.PublishSingleJSONResponse(ctx, settleTC, destRel, settledRaw, origin, meta)
	if err != nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, err)
	}
	return out
}
