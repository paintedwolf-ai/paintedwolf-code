package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
)

const pendingVerifySaveAsSubdir = "pending-verify"

type refCountLock struct {
	mu   sync.Mutex
	refs int
}

var (
	pendingVerifyLocksMu sync.Mutex
	pendingVerifyLocks   = map[string]*refCountLock{}
)

// lockPendingVerify acquires a reference-counted per-program mutex and deletes
// the map entry when the last holder releases it so lock retention stays bounded.
func lockPendingVerify(programID string) func() {
	pendingVerifyLocksMu.Lock()
	l := pendingVerifyLocks[programID]
	if l == nil {
		l = &refCountLock{}
		pendingVerifyLocks[programID] = l
	}
	l.refs++
	pendingVerifyLocksMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		pendingVerifyLocksMu.Lock()
		l.refs--
		if l.refs == 0 && pendingVerifyLocks[programID] == l {
			delete(pendingVerifyLocks, programID)
		}
		pendingVerifyLocksMu.Unlock()
	}
}

type pendingVerifySaveAsRecord struct {
	SessionID    string         `json:"session_id"`
	InvocationID string         `json:"invocation_id"`
	ProgramID    string         `json:"program_id"`
	DestRel      string         `json:"dest_rel"`
	OriginalArgs map[string]any `json:"original_args,omitempty"`
}

func pendingVerifyRecordRel(programID string) string {
	return pendingVerifySaveAsSubdir + "/" + programID + ".json"
}

// persistPendingVerifySaveAs durably binds the preflighted destination and
// original occurrence identity under host-owned metadata BEFORE a parked or
// backgrounded verify program starts its async job or relinquishes control.
// Any persistence error is returned so the caller never promises pending export
// without durable ownership.
func (r *ProgramRuntime) persistPendingVerifySaveAs(run *programRun) error {
	if r == nil || run == nil || run.tool != "verify" {
		return nil
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return nil
	}
	programID := strings.TrimSpace(run.root.Identity.ProgramID)
	if programID == "" {
		return fmt.Errorf("%w: missing program identity for pending verify save_as", scratchexport.ErrOutcomePersistence)
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

	metaDir := strings.TrimSpace(run.tc.Host.SessionScratchExportMetaDir)
	scratchDir := strings.TrimSpace(run.tc.Host.SessionScratchDir)
	sessionID := strings.TrimSpace(run.tc.Identity.SessionID)
	invID := strings.TrimSpace(run.tc.Invocation.ID)
	if invID == "" {
		invID = strings.TrimSpace(run.parentReceipt)
	}
	if metaDir == "" || scratchDir == "" || sessionID == "" || invID == "" {
		return fmt.Errorf("%w: missing host metadata or occurrence identity for pending verify save_as", scratchexport.ErrOutcomePersistence)
	}
	dest, err := scratchexport.NormalizeDestination(destRel)
	if err != nil {
		return err
	}
	rec := pendingVerifySaveAsRecord{
		SessionID:    sessionID,
		InvocationID: invID,
		ProgramID:    programID,
		DestRel:      dest.RelPath,
		OriginalArgs: run.tc.Execution.PendingSaveAsArgs,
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
	if err != nil {
		return fmt.Errorf("%w: %w", scratchexport.ErrOutcomePersistence, err)
	}
	return nil
}

func (r *ProgramRuntime) resolveScratchAuthorizer(tc tools.ToolContext, sessionID string) func(context.Context, scratchexport.Destination) error {
	if r != nil && r.AuthorizeScratchWrite != nil {
		return func(ctx context.Context, dest scratchexport.Destination) error {
			if tc.Host.AuthorizeScratchWrite != nil {
				if err := tc.Host.AuthorizeScratchWrite(ctx, dest); err != nil {
					return err
				}
			}
			return r.AuthorizeScratchWrite(ctx, sessionID, dest)
		}
	}
	if tc.Host.AuthorizeScratchWrite != nil {
		return tc.Host.AuthorizeScratchWrite
	}
	// Fail closed when no live scratch write authorizer is configured.
	return func(context.Context, scratchexport.Destination) error {
		return scratchexport.ErrWriteNotAuthorized
	}
}

func (r *ProgramRuntime) settlePendingVerifySaveAs(ctx context.Context, run *programRun, settledRaw string) string {
	if r == nil || run == nil || run.tool != "verify" {
		return settledRaw
	}
	destRel := strings.TrimSpace(run.tc.Execution.PendingSaveAs)
	if destRel == "" {
		return settledRaw
	}
	programID := strings.TrimSpace(run.root.Identity.ProgramID)
	if programID != "" {
		unlock := lockPendingVerify(programID)
		defer unlock()
	}
	settleTC := run.tc
	if strings.TrimSpace(settleTC.Invocation.ID) == "" {
		settleTC.Invocation.ID = strings.TrimSpace(run.parentReceipt)
	}
	if settleTC.Host.ScratchExport == nil {
		settleTC.Host.ScratchExport = r.ScratchExport
	}
	settleTC.Host.AuthorizeScratchWrite = r.resolveScratchAuthorizer(settleTC, settleTC.Identity.SessionID)
	// Keep pending-verify/<programID>.json intact for the session lifetime so
	// restart and duplicate ReceiptResult calls always recover/replay the exact
	// first bounded response (including late export_error) rather than falling
	// back to a bare program result.
	return settleVerifyExportOnce(ctx, settleTC, destRel, settledRaw)
}

func (r *ProgramRuntime) settlePendingVerifySaveAsByProgramID(ctx context.Context, sessionID, programID, parentReceiptID, settledRaw string) string {
	if r == nil || r.ScratchExport == nil || r.ScratchExportDirs == nil {
		return settledRaw
	}
	programID = strings.TrimSpace(programID)
	if programID == "" {
		return settledRaw
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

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
		return scratchexport.AttachExportFailure(settledRaw, "", scratchexport.ErrOutcomePersistence)
	}
	var rec pendingVerifySaveAsRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return scratchexport.AttachExportFailure(settledRaw, "", scratchexport.ErrOutcomePersistence)
	}
	dest, destErr := scratchexport.NormalizeDestination(rec.DestRel)
	if destErr != nil {
		return scratchexport.AttachExportFailure(settledRaw, "", destErr)
	}
	// Require positive match to non-empty authoritative parent receipt identity
	// AND original destination bound to invocation_receipts.args_digest.
	parentReceiptID = strings.TrimSpace(parentReceiptID)
	if parentReceiptID == "" ||
		rec.SessionID != strings.TrimSpace(sessionID) ||
		rec.ProgramID != programID ||
		strings.TrimSpace(rec.InvocationID) == "" ||
		rec.InvocationID != parentReceiptID {
		return scratchexport.AttachExportFailure(settledRaw, dest.RelPath, scratchexport.ErrWriteNotAuthorized)
	}
	if !r.verifyPendingDestinationAgainstReceipt(ctx, sessionID, parentReceiptID, dest.RelPath, rec.OriginalArgs) {
		return scratchexport.AttachExportFailure(settledRaw, dest.RelPath, scratchexport.ErrWriteNotAuthorized)
	}
	// Fail closed if no real runtime scratch write authorizer is configured.
	auth := r.resolveScratchAuthorizer(tools.ToolContext{}, rec.SessionID)
	settleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: rec.InvocationID},
		Identity:   tools.InvocationIdentity{SessionID: rec.SessionID},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               r.ScratchExport,
			AuthorizeScratchWrite:       auth,
		},
	}
	return settleVerifyExportOnce(ctx, settleTC, dest.RelPath, settledRaw)
}

func (r *ProgramRuntime) verifyPendingDestinationAgainstReceipt(ctx context.Context, sessionID, receiptID, destRel string, origArgs map[string]any) bool {
	if r == nil || r.Recorder == nil || len(origArgs) == 0 {
		return false
	}
	rawSaveAs, hasSaveAs, saveErr := tools.SaveAsArg(origArgs)
	if saveErr != nil || !hasSaveAs {
		return false
	}
	origDest, normErr := scratchexport.NormalizeDestination(rawSaveAs)
	if normErr != nil || origDest.RelPath != destRel {
		return false
	}
	gotDigest, digestErr := invocation.ToolArgsDigest("verify", origArgs)
	if digestErr != nil || gotDigest == "" {
		return false
	}
	toolName, wantDigest, ok, err := r.Recorder.ReceiptVerifyOrigin(ctx, sessionID, receiptID)
	if err != nil || !ok || toolName != "verify" || wantDigest == "" || gotDigest != wantDigest {
		return false
	}
	return true
}

func settleVerifyExportOnce(ctx context.Context, settleTC tools.ToolContext, destRel, settledRaw string) string {
	svc := settleTC.Host.ScratchExport
	if svc == nil {
		return scratchexport.AttachExportFailure(settledRaw, destRel, scratchexport.ErrScratchUnavailable)
	}
	// 1. Check durable replay first (idempotent across duplicate delivery & restart),
	// enforcing live write-door authorization on every settlement/replay check.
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
		failedBody := scratchexport.AttachExportFailure(settledRaw, destRel, lookupErr)
		// Persist terminal denial so a previously denied settlement cannot
		// become a later successful write if policy is later relaxed!
		if errors.Is(lookupErr, scratchexport.ErrWriteNotAuthorized) {
			out := scratchexport.NewExportFailure(scratchexport.SafeScratchDestDisplay(destRel), lookupErr)
			out.ResponseBody = failedBody
			_ = svc.RecordFinalResponse(ctx, settleTC.Identity.SessionID, settleTC.Invocation.ID, out)
		}
		return failedBody
	}
	if found {
		if body, fmtErr := tools.FormatReplayedSaveAs(&replayed); fmtErr == nil && strings.TrimSpace(body) != "" {
			return body
		}
		if strings.TrimSpace(replayed.ResponseBody) != "" {
			return replayed.ResponseBody
		}
	}
	// 2. Publish once with opaque/mixed custody; late publication failures are
	// attached visibly to settledRaw with safe static diagnostics (never raw host paths).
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
