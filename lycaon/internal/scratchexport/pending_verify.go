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
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
)

const pendingVerifySubdir = "pending-verify"

// VerifyOriginLookup is the narrow read-side query dependency used to bind a
// pending verify export to its authoritative invocation receipt.
type VerifyOriginLookup interface {
	VerifyReceiptOrigin(ctx context.Context, sessionID, receiptID string) (toolName, argsDigest string, ok bool, err error)
}

// PendingVerifyBinding binds one parked or backgrounded verify program to its
// preflighted relative scratch destination and authoritative receipt digest
// under host-owned metadata WITHOUT storing raw verify commands or arguments.
type PendingVerifyBinding struct {
	SessionID    string `json:"session_id"`
	InvocationID string `json:"invocation_id"`
	ProgramID    string `json:"program_id"`
	DestRel      string `json:"dest_rel"`
	DestBinding  string `json:"dest_binding"`
	SpillCeiling int64  `json:"spill_ceiling,omitempty"`
	SurfaceID    string `json:"surface_id,omitempty"`
}

func pendingVerifyRel(programID string) string {
	return pendingVerifySubdir + "/" + programID + ".json"
}

// SavePendingVerifyBinding atomically writes a pending-verify binding under hostMetaRoot.
func SavePendingVerifyBinding(hostMetaRoot string, rec PendingVerifyBinding) error {
	if strings.TrimSpace(hostMetaRoot) == "" || strings.TrimSpace(rec.ProgramID) == "" {
		return fmt.Errorf("%w: host metadata root and program identity required", ErrOutcomePersistence)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: hostMetaRoot, Rel: filepath.FromSlash(pendingVerifyRel(rec.ProgramID))},
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOutcomePersistence, err)
	}
	return nil
}

// LoadPendingVerifyBinding reads a pending-verify binding under hostMetaRoot via
// a rooted descriptor. Returns (zero, false, nil) when no binding exists.
func LoadPendingVerifyBinding(hostMetaRoot, programID string) (PendingVerifyBinding, bool, error) {
	if strings.TrimSpace(hostMetaRoot) == "" || strings.TrimSpace(programID) == "" {
		return PendingVerifyBinding{}, false, nil
	}
	root, err := fseffect.OpenReadRoot(hostMetaRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PendingVerifyBinding{}, false, nil
		}
		return PendingVerifyBinding{}, false, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.FromSlash(pendingVerifyRel(programID)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PendingVerifyBinding{}, false, nil
		}
		return PendingVerifyBinding{}, false, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return PendingVerifyBinding{}, false, err
	}
	var rec PendingVerifyBinding
	if err := json.Unmarshal(raw, &rec); err != nil {
		return PendingVerifyBinding{}, false, err
	}
	return rec, true, nil
}

type refCountLock struct {
	mu   sync.Mutex
	refs int
}

var (
	pendingVerifyLocksMu sync.Mutex
	pendingVerifyLocks   = map[string]*refCountLock{}
)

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

func computeVerifyDestBinding(sessionID, invocationID, argsDigest, destRel, surfaceID string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(sessionID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(invocationID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(argsDigest)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(destRel)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(surfaceID)))
	return hex.EncodeToString(h.Sum(nil))
}

// PendingVerifyCoordinator owns durable binding, occurrence locking,
// authorization checks, replay, and write-once publication for parked and
// backgrounded verify save_as exports.
type PendingVerifyCoordinator struct {
	Service        *Service
	OriginLookup   VerifyOriginLookup
	SessionDirs    func(ctx context.Context, sessionID string) (scratchDir, metaDir string, exists bool, err error)
	AuthorizeWrite func(ctx context.Context, sessionID string, dest scratch.Destination) error
	WithSurface    func(ctx context.Context, surfaceID string) context.Context
}

// PersistPendingRequest carries the preflighted destination and host paths for
// a verify program before it parks or detaches to background.
type PersistPendingRequest struct {
	SessionID    string
	InvocationID string
	ProgramID    string
	DestRel      string
	ScratchDir   string
	MetaDir      string
	SpillCeiling int64
	SurfaceID    string
}

// PersistPending durably binds the destination to the authoritative verify
// receipt BEFORE the async job starts or relinquishes control.
func (c PendingVerifyCoordinator) PersistPending(ctx context.Context, req PersistPendingRequest) error {
	destRel := strings.TrimSpace(req.DestRel)
	if destRel == "" {
		return nil
	}
	programID := strings.TrimSpace(req.ProgramID)
	if programID == "" {
		return fmt.Errorf("%w: missing program identity for pending verify save_as", ErrOutcomePersistence)
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

	metaDir := strings.TrimSpace(req.MetaDir)
	scratchDir := strings.TrimSpace(req.ScratchDir)
	sessionID := strings.TrimSpace(req.SessionID)
	invID := strings.TrimSpace(req.InvocationID)
	if metaDir == "" || scratchDir == "" || sessionID == "" || invID == "" || c.OriginLookup == nil {
		return fmt.Errorf("%w: missing host metadata or occurrence identity for pending verify save_as", ErrOutcomePersistence)
	}
	dest, err := scratch.NormalizeDestination(destRel)
	if err != nil {
		return err
	}
	toolName, argsDigest, ok, recErr := c.OriginLookup.VerifyReceiptOrigin(ctx, sessionID, invID)
	if recErr != nil || !ok || toolName != "verify" || strings.TrimSpace(argsDigest) == "" {
		return fmt.Errorf("%w: authoritative verify receipt unavailable", ErrOutcomePersistence)
	}
	surfaceID := strings.TrimSpace(req.SurfaceID)
	return SavePendingVerifyBinding(metaDir, PendingVerifyBinding{
		SessionID:    sessionID,
		InvocationID: invID,
		ProgramID:    programID,
		DestRel:      dest.RelPath,
		DestBinding:  computeVerifyDestBinding(sessionID, invID, argsDigest, dest.RelPath, surfaceID),
		SpillCeiling: req.SpillCeiling,
		SurfaceID:    surfaceID,
	})
}

// SettleVerifyRequest carries the settled verify payload and occurrence context.
type SettleVerifyRequest struct {
	SessionID      string
	InvocationID   string
	ProgramID      string
	DestRel        string
	ScratchDir     string
	MetaDir        string
	SpillCeiling   int64
	SurfaceID      string
	SettledRaw     string
	Meta           map[string]any
	CallAuthorizer func(context.Context, scratch.Destination) error
}

// SettlePending publishes or replays one parked/backgrounded verify export once.
func (c PendingVerifyCoordinator) SettlePending(ctx context.Context, req SettleVerifyRequest) string {
	destRel := strings.TrimSpace(req.DestRel)
	if destRel == "" {
		return req.SettledRaw
	}
	if programID := strings.TrimSpace(req.ProgramID); programID != "" {
		unlock := lockPendingVerify(programID)
		defer unlock()
	}
	if c.WithSurface != nil {
		ctx = c.WithSurface(ctx, strings.TrimSpace(req.SurfaceID))
	}
	auth := c.resolveAuthorizer(req.SessionID, req.CallAuthorizer)
	return c.settleOnce(ctx, req.SessionID, req.InvocationID, req.ScratchDir, req.MetaDir, destRel, req.SpillCeiling, req.SettledRaw, req.Meta, auth)
}

// SettleByProgramID loads a persisted pending-verify binding on restart or
// duplicate delivery, verifies its authoritative receipt binding, and settles once.
func (c PendingVerifyCoordinator) SettleByProgramID(ctx context.Context, sessionID, programID, parentReceiptID, settledRaw string) string {
	if c.Service == nil || c.SessionDirs == nil {
		return settledRaw
	}
	programID = strings.TrimSpace(programID)
	if programID == "" {
		return settledRaw
	}
	unlock := lockPendingVerify(programID)
	defer unlock()

	scratchDir, metaDir, exists, err := c.SessionDirs(ctx, sessionID)
	if err != nil || !exists || strings.TrimSpace(metaDir) == "" || strings.TrimSpace(scratchDir) == "" {
		return settledRaw
	}
	rec, found, err := LoadPendingVerifyBinding(metaDir, programID)
	if err != nil {
		return AttachExportFailure(settledRaw, "", ErrOutcomePersistence)
	}
	if !found {
		return settledRaw
	}
	dest, destErr := scratch.NormalizeDestination(rec.DestRel)
	if destErr != nil {
		return AttachExportFailure(settledRaw, "", destErr)
	}
	parentReceiptID = strings.TrimSpace(parentReceiptID)
	if parentReceiptID == "" ||
		rec.SessionID != strings.TrimSpace(sessionID) ||
		rec.ProgramID != programID ||
		strings.TrimSpace(rec.InvocationID) == "" ||
		rec.InvocationID != parentReceiptID ||
		!c.verifyBinding(ctx, sessionID, parentReceiptID, dest.RelPath, rec.SurfaceID, rec.DestBinding) {
		return AttachExportFailure(settledRaw, dest.RelPath, ErrWriteNotAuthorized)
	}
	if c.WithSurface != nil {
		ctx = c.WithSurface(ctx, strings.TrimSpace(rec.SurfaceID))
	}
	auth := c.resolveAuthorizer(rec.SessionID, nil)
	return c.settleOnce(ctx, rec.SessionID, rec.InvocationID, scratchDir, metaDir, dest.RelPath, rec.SpillCeiling, settledRaw, map[string]any{"tool": "verify"}, auth)
}

func (c PendingVerifyCoordinator) resolveAuthorizer(sessionID string, callAuth func(context.Context, scratch.Destination) error) func(context.Context, scratch.Destination) error {
	if c.AuthorizeWrite != nil {
		return func(ctx context.Context, dest scratch.Destination) error {
			if callAuth != nil {
				if err := callAuth(ctx, dest); err != nil {
					return err
				}
			}
			return c.AuthorizeWrite(ctx, sessionID, dest)
		}
	}
	if callAuth != nil {
		return callAuth
	}
	return func(context.Context, scratch.Destination) error {
		return ErrWriteNotAuthorized
	}
}

func (c PendingVerifyCoordinator) verifyBinding(ctx context.Context, sessionID, receiptID, destRel, surfaceID, gotBinding string) bool {
	if c.OriginLookup == nil || strings.TrimSpace(gotBinding) == "" {
		return false
	}
	toolName, argsDigest, ok, err := c.OriginLookup.VerifyReceiptOrigin(ctx, sessionID, receiptID)
	if err != nil || !ok || toolName != "verify" || strings.TrimSpace(argsDigest) == "" {
		return false
	}
	return gotBinding == computeVerifyDestBinding(sessionID, receiptID, argsDigest, destRel, surfaceID)
}

func (c PendingVerifyCoordinator) settleOnce(
	ctx context.Context,
	sessionID, invocationID, scratchDir, metaDir, destRel string,
	spillCeiling int64,
	settledRaw string,
	meta map[string]any,
	auth func(context.Context, scratch.Destination) error,
) string {
	if c.Service == nil {
		return AttachExportFailure(settledRaw, destRel, ErrScratchUnavailable)
	}
	_, replayed, found, lookupErr := c.Service.LookupReplay(ctx, sessionID, invocationID, scratchDir, metaDir, destRel, auth)
	if lookupErr != nil {
		failedBody := AttachExportFailure(settledRaw, destRel, lookupErr)
		if errors.Is(lookupErr, ErrWriteNotAuthorized) {
			_ = c.Service.RecordTerminalDenial(ctx, metaDir, sessionID, invocationID, destRel, failedBody, lookupErr)
		}
		return failedBody
	}
	if found {
		if strings.TrimSpace(replayed.ResponseBody) != "" {
			return replayed.ResponseBody
		}
		if replayed.Receipt != nil {
			if body, fmtErr := FormatSavedEnvelope(*replayed.Receipt, meta); fmtErr == nil && strings.TrimSpace(body) != "" {
				return body
			}
		}
	}
	origin := OriginInput{
		Custody:           CustodyMixed,
		ExternalUntrusted: true,
		SourceTool:        "verify",
		ExactMappingValid: false,
	}
	if meta == nil {
		meta = map[string]any{"tool": "verify"}
	}
	var settledProbe struct {
		Truncated bool `json:"truncated"`
	}
	_ = json.Unmarshal([]byte(settledRaw), &settledProbe)
	receipt, err := c.Service.Publish(ctx, ServiceRequest{
		SessionID:              sessionID,
		InvocationID:           invocationID,
		ScratchRoot:            scratchDir,
		HostMetaRoot:           metaDir,
		Destination:            destRel,
		ConfiguredSpillCeiling: spillCeiling,
		Origin:                 origin,
		AuthorizeWrite:         auth,
		Frame: func(limit int64) (FramedPayload, error) {
			return FrameJSONEnvelope(json.RawMessage(settledRaw), limit, settledProbe.Truncated, nil, nil, nil)
		},
		FormatResponse: func(rec Receipt) (string, error) {
			return FormatSavedEnvelope(rec, meta)
		},
		FallbackResponse: func(exportErr error) string {
			return AttachExportFailure(settledRaw, destRel, exportErr)
		},
	})
	if err != nil {
		return AttachExportFailure(settledRaw, destRel, err)
	}
	body, fmtErr := FormatSavedEnvelope(receipt, meta)
	if fmtErr != nil {
		return AttachExportFailure(settledRaw, destRel, fmtErr)
	}
	return body
}
