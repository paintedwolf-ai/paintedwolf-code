package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type mutationTarget struct {
	Abs      string
	Location fseffect.Location
}

func resolvedMutationTarget(resolved projectpaths.Resolved) mutationTarget {
	return mutationTarget{Abs: resolved.Abs, Location: resolved.EffectLocation()}
}

func ensureIgnoreOverlayFormat(loc fseffect.Location) error {
	rel := filepath.ToSlash(filepath.Clean(loc.Rel))
	target := settingsoverlay.Rel(settingsoverlay.BasenameIgnores)
	if rel == target {
		if strings.TrimSpace(loc.Root) != "" {
			return settingsoverlay.EnsureCurrentFormat(loc.Root)
		}
		return nil
	}
	if strings.HasSuffix(rel, "/"+target) {
		sub := strings.TrimSuffix(rel, "/"+target)
		root := filepath.Join(loc.Root, sub)
		return settingsoverlay.EnsureCurrentFormat(root)
	}
	return nil
}

func applyAgentFile(ctx context.Context, tctx tools.ToolContext, target mutationTarget, after, before []byte, baseSHA256 string) error {
	return applyAgentFileAdmitted(ctx, tctx, target, after, before, baseSHA256, nil)
}

// applyAgentFileAdmitted runs admit after review and the base check, just
// before the reviewed bytes commit, so pinned inputs cannot move during review.
func applyAgentFileAdmitted(ctx context.Context, tctx tools.ToolContext, target mutationTarget, after, before []byte, baseSHA256 string, admit func() error) error {
	approved, err := admitMutation(ctx, tctx, target)
	if err != nil {
		return err
	}
	return replaceAgentFile(ctx, tctx, approved, after, before, baseSHA256, admit)
}

func replaceAgentFile(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, after, before []byte, baseSHA256 string, admit func() error) error {
	if before == nil && baseSHA256 != "" {
		before = []byte{}
	}
	op := api.SourceChangeOpWrite
	if before == nil {
		op = api.SourceChangeOpCreate
	}
	mutation := agentMutation{Op: op, AbsPath: target.Abs, After: after, Before: before,
		BeforeSHA256: hashExistingBytes(before), AfterSHA256: textfile.SHA256(after)}
	var journal sourceeffect.Pending
	var delivery *secretcap.PreparedDelivery
	if err := tctx.EnsureWorkerParents(ctx, target.Abs); err != nil {
		return err
	}
	result, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: target.Location, Source: bytes.NewReader(after), Mode: 0o644, PreserveMode: true,
		ReviewStaged: func(current fseffect.Target, _ fseffect.Result) error {
			if err := verifyTextWriteBase(current, target.Abs, baseSHA256); err != nil {
				return err
			}
			if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false); err != nil {
				tctx.WithholdFileDelivery(ctx)
				return err
			}
			return nil
		},
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := ensureIgnoreOverlayFormat(target.Location); err != nil {
				return err
			}
			if err := verifyTextWriteBase(current, target.Abs, baseSHA256); err != nil {
				return err
			}
			if err := verifyMutationSnapshot(ctx, target.Location, mutation.BeforeSHA256, false); err != nil {
				return err
			}
			if admit != nil {
				if err := admit(); err != nil {
					return err
				}
			}
			var err error
			journal, err = prepareAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false)
			if err != nil {
				return err
			}
			delivery, err = tctx.PrepareFileDelivery(ctx)
			if err != nil {
				return err
			}
			return checkAgentMutationPolicies(ctx, tctx, mutation)
		},
	})
	if result.Publication.Committed() {
		delivery.Commit(ctx)
		observeCommittedWorkerWrite(ctx, tctx, target.Abs, mutation.AfterSHA256, int64(len(after)))
	}
	return finishAgentMutation(ctx, tctx, mutation, journal, err)
}

// newFileMode is a request's creation mode; zero leaves the ordinary mode.
func newFileMode(mode os.FileMode) *os.FileMode {
	if mode == 0 {
		return nil
	}
	return &mode
}

type agentStreamRequest struct {
	Memory *toolcontract.ProgramMemory
	// CopyBuffer is caller-admitted scratch retained until the stage closes.
	CopyBuffer []byte
	// Mode applies to a new file; nil uses the ordinary write mode.
	Mode         *os.FileMode
	Target       mutationTarget
	Source       io.Reader
	KnownAbsent  bool
	BeforeCommit func(fseffect.Target, fseffect.Result) error
}

func applyAgentStream(ctx context.Context, tctx tools.ToolContext, req agentStreamRequest) (fseffect.Result, error) {

	stage, result, err := stageAgentStream(ctx, tctx, req)
	if err != nil {
		return result, err
	}
	defer stage.Close()
	return stage.Commit(ctx, tctx)
}

func stageAgentStream(ctx context.Context, tctx tools.ToolContext, req agentStreamRequest) (*agentStreamStage, fseffect.Result, error) {
	destination, err := admitMutation(ctx, tctx, req.Target)
	if err != nil {
		return nil, fseffect.Result{}, err
	}
	return stageAdmittedStream(ctx, tctx, destination, req)
}

func stageAdmittedStream(ctx context.Context, tctx tools.ToolContext, destination *admittedTarget, req agentStreamRequest) (*agentStreamStage, fseffect.Result, error) {
	workingBytes := int64(40 << 10) // fixed metadata and overlapping verification scratch
	if len(req.CopyBuffer) == 0 {
		workingBytes += 32 << 10
	}
	var releaseWorking func()
	if req.Memory != nil {
		release, err := req.Memory.Reserve(ctx, workingBytes)
		if err != nil {
			return nil, fseffect.Result{}, err
		}
		releaseWorking = release
	}
	// Admit fixed stage metadata plus overlapping copy and verification scratch.
	stage := &agentStreamStage{target: destination, releaseWorking: releaseWorking, copyBuffer: req.CopyBuffer}
	if req.Memory != nil && len(stage.copyBuffer) == 0 {
		stage.copyBuffer = make([]byte, 32<<10)
	}
	ready := false
	defer func() {
		if !ready {
			stage.Close()
		}
	}()

	var before agentFileEvidence
	if !req.KnownAbsent {
		var err error
		before, err = captureAgentFileAt(destination.Location, ctx, req.Memory, true)
		if err != nil {
			return nil, fseffect.Result{}, err
		}
	}
	op := api.SourceChangeOpWrite
	if !before.exists {
		op = api.SourceChangeOpCreate
	}
	stage.releaseBefore = before.release
	stage.mutation = agentMutation{Memory: req.Memory, Op: op, AbsPath: destination.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size}
	mutation := &stage.mutation
	stage.captured = revisionCapture{ctx: ctx, memory: req.Memory}
	captured := &stage.captured
	mode := os.FileMode(0o644)
	if req.Mode != nil {
		mode = *req.Mode
	}
	if err := tctx.EnsureWorkerParents(ctx, destination.Abs); err != nil {
		return nil, fseffect.Result{}, err
	}
	replacement, result, err := fseffect.StageReplace(fseffect.ReplaceRequest{
		Location: destination.Location, Source: io.TeeReader(req.Source, captured), Mode: mode, PreserveMode: !req.KnownAbsent, CopyBuffer: stage.copyBuffer,
		ReviewStaged: func(target fseffect.Target, staged fseffect.Result) error {
			if req.BeforeCommit != nil {
				if err := req.BeforeCommit(target, staged); err != nil {
					return err
				}
			}
			mutation.AfterSHA256, mutation.AfterSize = staged.SHA256, staged.Bytes
			mutation.After = captured.bytes()
			if req.Memory != nil {
				// Bound review strings, JSON staging, retained plans and ledger clones
				// while the captured backing capacity remains separately charged.
				reserved := int64(16<<10) + 6*int64(len(mutation.Before)+len(mutation.After)) + 8*int64(len(destination.Abs)+len(destination.Location.Root)+len(destination.Location.Rel))
				release, err := req.Memory.ReserveProgramState(ctx, reserved)
				if err != nil {
					return err
				}
				stage.releasePlan = release
			}
			operation := api.AgentIntentOperationWrite
			if mutation.Op == api.SourceChangeOpCreate {
				operation = api.AgentIntentOperationCreate
			}
			reportMutationIntent(tctx, *mutation, destination.Location, fseffect.Location{}, operation)
			if err := reviewHeldAgentMutation(ctx, tctx, *mutation, destination.Location, target); err != nil {
				tctx.WithholdFileDelivery(ctx)
				return err
			}
			return nil
		},
		BeforeCommit: func(target fseffect.Target, staged fseffect.Result) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if req.BeforeCommit != nil {
				if err := req.BeforeCommit(target, staged); err != nil {
					return err
				}
			}
			if err := ensureIgnoreOverlayFormat(destination.Location); err != nil {
				return err
			}
			if err := verifyHeldMutationSnapshot(ctx, destination.Location, target, mutation.BeforeSHA256); err != nil {
				return err
			}
			if err := setAsideUnversionedFile(ctx, tctx, destination, mutation); err != nil {
				return err
			}
			var prepareErr error
			if !stage.batchPrepared {
				stage.journal, prepareErr = prepareAgentMutation(ctx, tctx, *mutation, destination.Location, fseffect.Location{}, false)
				if prepareErr != nil {
					return prepareErr
				}
			}
			stage.delivery, prepareErr = tctx.PrepareFileDelivery(ctx)
			if prepareErr != nil {
				return prepareErr
			}
			return checkAgentMutationPolicies(ctx, tctx, *mutation)
		},
	})
	if err != nil {
		return nil, result, err
	}
	stage.replacement = replacement
	ready = true
	return stage, result, nil
}

// setAsideUnversionedFile keeps a replaced file that is too large for source
// history in recovery before the write lands, so an overwrite never destroys
// the only copy. The write then records as a create.
func setAsideUnversionedFile(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, mutation *agentMutation) error {
	if mutation.Op != api.SourceChangeOpWrite || mutation.BeforeSize <= sourceblob.MaxRevisionContentBytes {
		return nil
	}
	if info, err := os.Lstat(target.Abs); err != nil || !info.Mode().IsRegular() {
		return err
	}
	replaced := agentMutation{Memory: mutation.Memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
		BeforeSHA256: mutation.BeforeSHA256, BeforeSize: mutation.BeforeSize}
	if _, ok := recoverableRemoval(tctx, replaced); !ok {
		return nil
	}
	if err := measureAgentRemoval(ctx, tctx, target.mutationTarget, &replaced, target.Location.Rel); err != nil {
		return err
	}
	if replaced.Unrecoverable {
		if err := reviewAgentMutation(ctx, tctx, replaced, target.Location, fseffect.Location{}, true); err != nil {
			return err
		}
	}
	if err := discardAgentEntry(ctx, tctx, target, replaced); err != nil {
		return fmt.Errorf("set aside replaced file: %w", err)
	}
	mutation.Op, mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize = api.SourceChangeOpCreate, nil, "", 0
	return nil
}

func removeAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, memory *toolcontract.ProgramMemory) error {
	return removeAgentPathObserved(ctx, tctx, target, memory, nil)
}

func removeAgentPathObserved(ctx context.Context, tctx tools.ToolContext, target mutationTarget, memory *toolcontract.ProgramMemory, onRemoved func(agentFileEvidence)) error {
	before, err := captureRemovedEntry(ctx, target.Location, memory, true)
	if err != nil {
		return err
	}

	if before.release != nil {
		defer before.release()
	}
	mutation := agentMutation{Memory: memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir, IsLink: before.isLink}
	if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
		return err
	}

	reportMutationIntent(tctx, mutation, target.Location, fseffect.Location{}, api.AgentIntentOperationDelete)
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, mutation.Unrecoverable); err != nil {
		return err
	}
	approved, err := admitMutation(ctx, tctx, target)
	if err != nil {
		return err
	}
	if err := discardAgentEntry(ctx, tctx, approved, mutation); err != nil {
		return err
	}
	if onRemoved != nil {
		onRemoved(before)
	}
	return nil
}

// discardAgentEntry uses the attached root's reviewed recovery plan;
// outside attached roots it removes the entry through the scoped effect door.
func discardAgentEntry(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, mutation agentMutation) error {
	if removal, ok := recoverableRemoval(tctx, mutation); ok {
		if err := checkAgentMutationPolicies(ctx, tctx, mutation); err != nil {
			return err
		}
		operationID, err := tctx.Source.SourceMutations.RemoveEntry(ctx, removal)
		if tctx.Effects.Out != nil && operationID != "" {
			tctx.Effects.Out.OwnerRef = operationID
		}
		var unavailable *sourceeffect.RecoveryUnavailableError
		if !mutation.Unrecoverable && errors.As(err, &unavailable) {
			if reviewErr := reviewUnavailableRemoval(ctx, tctx, target.mutationTarget, &mutation); reviewErr != nil {
				return reviewErr
			}
			removal, _ = recoverableRemoval(tctx, mutation)
			if err := checkAgentMutationPolicies(ctx, tctx, mutation); err != nil {
				return err
			}
			operationID, err = tctx.Source.SourceMutations.RemoveEntry(ctx, removal)
		}
		if tctx.Effects.Out != nil && operationID != "" {
			tctx.Effects.Out.OwnerRef = operationID
		}
		if err == nil {
			recordAgentMutationPaths(context.WithoutCancel(ctx), tctx, mutation)
		}
		return err
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false)
	if err != nil {
		return err
	}
	if mutation.Recursive {
		identity, idErr := fspath.EntryIdentity(target.Abs)
		if idErr != nil {
			_ = finishAgentMutation(ctx, tctx, mutation, journal, idErr)
			return idErr
		}
		return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() error {
			return fseffect.RemoveTreeGuarded(target.Location, identity)
		})
	}
	remove := fseffect.RemoveRequest{Location: target.Location}
	if mutation.IsLink {
		remove.LinkSHA256 = mutation.BeforeSHA256
	} else if mutation.BeforeSHA256 != "" {
		remove.BeforeCommit = func(current fseffect.Target) error {
			f, openErr := current.Open()
			if openErr != nil {
				return openErr
			}
			defer func() { _ = f.Close() }()
			h := sha256.New()
			if _, copyErr := io.Copy(h, f); copyErr != nil {
				return copyErr
			}
			if hex.EncodeToString(h.Sum(nil)) != mutation.BeforeSHA256 {
				return fmt.Errorf("remove conflict: path changed after inspection")
			}
			return nil
		}
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() error {
		return fseffect.Remove(remove)
	})
}

func mkdirAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode os.FileMode) (int, error) {
	approved, err := admitMutation(ctx, tctx, target)
	if err != nil {
		return 0, err
	}
	return mkdirAdmitted(ctx, tctx, approved, mode)
}

func mkdirAdmitted(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, mode os.FileMode) (int, error) {
	_, statErr := os.Lstat(target.Abs)
	if statErr == nil {
		return fseffect.MkdirAll(target.Location, mode)
	}
	if !os.IsNotExist(statErr) {
		return 0, statErr
	}
	mutation := agentMutation{Op: api.SourceChangeOpCreate, AbsPath: target.Abs, IsDir: true}
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false); err != nil {
		return 0, err
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false)
	if err != nil {
		return 0, err
	}
	var created int
	effectErr := applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() error {
		var err error
		created, err = fseffect.MkdirAll(target.Location, mode)
		return err
	})
	return created, effectErr
}

func renameAgentEntry(ctx context.Context, tctx tools.ToolContext, from, to mutationTarget, displacedBytes int64, memory *toolcontract.ProgramMemory, reviewDisplacedPolicy func() ([]sourceeffect.ReviewedFile, error)) error {
	source, err := admitMutation(ctx, tctx, from)
	if err != nil {
		return err
	}
	destination, err := admitMutation(ctx, tctx, to)
	if err != nil {
		return err
	}
	return relocateAgentEntry(ctx, tctx, source, destination, displacedBytes, memory, reviewDisplacedPolicy)
}

func relocateAgentEntry(ctx context.Context, tctx tools.ToolContext, from, to *admittedTarget, displacedBytes int64, memory *toolcontract.ProgramMemory, reviewDisplacedPolicy func() ([]sourceeffect.ReviewedFile, error)) error {
	identity, err := fspath.EntryIdentity(from.Abs)
	if err != nil {
		return err
	}
	after, err := captureAgentFileAt(from.Location, ctx, memory, true)
	if err != nil {
		return err
	}
	if after.release != nil {
		defer after.release()
	}
	before, err := captureRemovedEntry(ctx, to.Location, memory, true)
	if err != nil {
		return err
	}
	if before.release != nil {
		defer before.release()
	}
	beforeSize := before.size
	if before.isDir && displacedBytes > 0 {
		beforeSize = displacedBytes
	}
	mutation := agentMutation{Memory: memory, Op: api.SourceChangeOpRename, AbsPath: to.Abs, FromAbsPath: from.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize,
		After: after.content, AfterSHA256: after.sha256, AfterSize: after.size, IsDir: after.isDir}
	reportMutationIntent(tctx, mutation, to.Location, from.Location, api.AgentIntentOperationMove)
	if err := reviewAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false); err != nil {
		return err
	}
	if err := tctx.EnsureWorkerParents(ctx, to.Abs); err != nil {
		return err
	}
	replace := false
	if before.exists && before.isDir == after.isDir {
		// Preserve the replaced entry when native recovery is available.
		displaced := agentMutation{Memory: memory, Op: api.SourceChangeOpDelete, AbsPath: to.Abs,
			Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize, IsDir: before.isDir, Recursive: before.isDir}
		if reviewDisplacedPolicy != nil {
			reviewed, err := reviewDisplacedPolicy()
			if err != nil {
				return err
			}
			displaced.ReviewedFiles = reviewed
		}
		if _, ok := recoverableRemoval(tctx, displaced); ok {
			if err := measureAgentRemoval(ctx, tctx, to.mutationTarget, &displaced, to.Location.Rel); err != nil {
				return err
			}
			if displaced.Unrecoverable {
				if err := reviewAgentMutation(ctx, tctx, displaced, to.Location, fseffect.Location{}, true); err != nil {
					return err
				}
			}
			if err := discardAgentEntry(ctx, tctx, to, displaced); err != nil {
				return fmt.Errorf("set aside replaced destination: %w", err)
			}
			mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize = nil, "", 0
		} else if !before.isDir {
			replace = true
		} else {
			identity, idErr := fspath.EntryIdentity(to.Abs)
			if idErr != nil {
				return idErr
			}
			if err := checkAgentMutationPolicies(ctx, tctx, displaced); err != nil {
				return err
			}
			if err := fseffect.RemoveTreeGuarded(to.Location, identity); err != nil {
				return err
			}
		}
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false)
	if err != nil {
		return err
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() error {
		if replace {
			return fseffect.ReplaceByRelocateGuarded(from.Location, to.Location, identity)
		}
		return fseffect.RelocateGuarded(from.Location, to.Location, identity)
	})
}

// captureRemovedEntry reads the entry itself, including literal link text.
func captureRemovedEntry(ctx context.Context, loc fseffect.Location, memory *toolcontract.ProgramMemory, retainBody bool) (agentFileEvidence, error) {

	info, err := os.Lstat(filepath.Join(loc.Root, loc.Rel))
	if os.IsNotExist(err) {
		return agentFileEvidence{}, nil
	}
	if err != nil {
		return agentFileEvidence{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		root, openErr := os.OpenRoot(loc.Root)
		if openErr != nil {
			return agentFileEvidence{}, openErr
		}
		defer func() { _ = root.Close() }()
		target, readErr := root.Readlink(loc.Rel)
		if readErr != nil {
			return agentFileEvidence{}, readErr
		}
		content := []byte(target)
		return agentFileEvidence{exists: true, isLink: true, content: content, sha256: textfile.SHA256(content), size: int64(len(content))}, nil
	}
	return captureAgentFileAt(loc, ctx, memory, retainBody)
}

// Recovery snapshots cover removals in attached roots on durable branches.
func recoverableRemoval(tctx tools.ToolContext, m agentMutation) (sourceeffect.Removal, bool) {
	if tctx.Source.SourceMutations == nil {
		return sourceeffect.Removal{}, false
	}
	in, change, ok := agentCommitInputs(tctx, m)
	if !ok || in.BranchID.IsWorker() {
		return sourceeffect.Removal{}, false
	}
	root, _, located := tctx.SourceLocation(m.AbsPath)
	if !located {
		return sourceeffect.Removal{}, false
	}
	return sourceeffect.Removal{
		Memory:           m.Memory,
		Record:           in,
		Change:           change,
		RootPath:         root.Path,
		ReviewedSHA256:   m.BeforeSHA256,
		ReviewedFiles:    m.ReviewedFiles,
		Recursive:        m.Recursive,
		Unrecoverable:    m.Unrecoverable,
		ReviewedSnapshot: m.RemovalSnapshot,
	}, true
}

func chmodAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode os.FileMode) error {
	approved, err := admitMutation(ctx, tctx, target)
	if err != nil {
		return err
	}
	return chmodAdmitted(ctx, tctx, approved, mode)
}

func chmodAdmitted(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, mode os.FileMode) error {
	return applyAgentMetadataChange(ctx, tctx, target, fmt.Sprintf("Set file permissions to %04o.", mode.Perm()), func() error {
		_, err := fseffect.UpdateMode(fseffect.ModeUpdateRequest{
			Location: target.Location, Update: func(os.FileMode) os.FileMode { return mode },
		})
		return err
	})
}

// timesAgentPath sets access and modification times through the reviewed
// metadata path; a nil time is left unchanged.
func timesAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, access, modify *time.Time) error {
	return timesAgentPathChecked(ctx, tctx, target, access, modify, nil)
}

func timesAgentPathChecked(ctx context.Context, tctx tools.ToolContext, target mutationTarget, access, modify *time.Time, beforeCommit func(fseffect.Target) error) error {
	approved, err := admitMutation(ctx, tctx, target)
	if err != nil {
		return err
	}
	return timesAdmitted(ctx, tctx, approved, access, modify, beforeCommit)
}

func timesAdmitted(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, access, modify *time.Time, beforeCommit func(fseffect.Target) error) error {
	return applyAgentMetadataChange(ctx, tctx, target, timesDescription(access, modify), func() error {
		_, err := fseffect.ChangeTimes(fseffect.TimesRequest{
			Location:     target.Location,
			Access:       access,
			Modify:       modify,
			BeforeCommit: beforeCommit,
		})
		return err
	})
}

func timesDescription(access, modify *time.Time) string {
	parts := make([]string, 0, 2)
	if access != nil {
		parts = append(parts, "access time "+access.UTC().Format(time.RFC3339))
	}
	if modify != nil {
		parts = append(parts, "modification time "+modify.UTC().Format(time.RFC3339))
	}
	return "Set " + strings.Join(parts, " and ") + "."
}

func chownAgentPath(ctx context.Context, tctx tools.ToolContext, planned mutationTarget, uid, gid int) error {
	target, err := admitMutation(ctx, tctx, planned)
	if err != nil {
		return err
	}
	return applyAgentMetadataChange(ctx, tctx, target, fmt.Sprintf("Set file owner to uid %d and gid %d.", uid, gid), func() error {
		_, err := fseffect.ChangeOwnership(fseffect.OwnershipRequest{Location: target.Location, UID: uid, GID: gid})
		return err
	})
}

func applyAgentMetadataChange(ctx context.Context, tctx tools.ToolContext, target *admittedTarget, metadataChange string, apply func() error) error {
	// Metadata belongs to the inode, which a hard link shares with names the
	// host cannot see or review.
	if info, err := os.Lstat(target.Abs); err == nil && info.Mode().IsRegular() && fspath.ObserveFile(info).Links > 1 {
		return &toolrejection.ToolReject{Code: policycode.MetadataTargetHardLinked, Data: map[string]any{"path": filepath.ToSlash(target.Location.Rel)}}
	}
	evidence, err := captureAgentFileAt(target.Location, ctx, nil, true)
	if err != nil {
		return err
	}
	mutation := agentMutation{Op: api.SourceChangeOpWrite, AbsPath: target.Abs,
		Before: evidence.content, BeforeSHA256: evidence.sha256, BeforeSize: evidence.size,
		After: evidence.content, AfterSHA256: evidence.sha256, AfterSize: evidence.size, IsDir: evidence.isDir, MetadataChange: metadataChange}
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, true); err != nil {
		return err
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, true)
	if err != nil {
		return err
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, apply)
}

// publishAgentStreams closes the durable-intent transaction before touching any
// destination. Each held replacement still revalidates its own target at commit.
func publishAgentStreams(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, streams []*agentStreamStage) ([]sourceeffect.Completion, sourceeffect.PendingEffects, error) {
	plans := make([]sourceeffect.Plan, 0, len(streams))
	mutations := make([]agentMutation, 0, len(streams))
	var workspaceID string
	if tc.Identity.ProjectID != "" {
		workspaceID = sourceworkspace.ID(tc.Identity.ProjectID, tc.Source.Roots)
	}
	for _, stream := range streams {
		record, change, ok := agentCommitInputsWithWorkspace(tc, stream.mutation, workspaceID)
		if tc.Source.SourceMutations == nil || !ok {
			completions, err := publishIndividualStreams(ctx, tc, streams)
			return completions, nil, err
		}
		plans = append(plans, sourceeffect.Plan{Record: record, Change: change, Target: stream.target.Location})
		mutations = append(mutations, stream.mutation)
	}
	completions := make([]sourceeffect.Completion, len(streams))
	if err := checkAgentMutationPolicies(ctx, tc, mutations...); err != nil {
		return completions, nil, err
	}
	pending, err := tc.Source.SourceMutations.PrepareEffects(ctx, memory, plans)
	if err != nil {
		return completions, nil, err
	}
	ids := pending.IDs()
	var publicationErr error
	for i, stream := range streams {
		stream.batchPrepared = true
		if tc.Effects.Out != nil {
			tc.Effects.Out.OwnerRef = ids[i]
		}
		completions[i].Attempted = true
		completions[i].Result, completions[i].Err = stream.publish(ctx, tc)
		if completions[i].Err != nil {
			publicationErr = completions[i].Err
			break
		}
	}
	err = pending.Record(ctx, completions)
	if err != nil {
		pending.Close()
		pending = nil
	}
	for i, completion := range completions {
		if completion.Result.Publication.Committed() {
			recordAgentMutationPaths(context.WithoutCancel(ctx), tc, streams[i].mutation)
			tc.RecordModelAuthoredCredentials(ctx, streams[i].mutation.AbsPath, streams[i].mutation.After)
		}
	}
	return completions, pending, errors.Join(publicationErr, err)
}

// Mixed attribution scopes publish and settle each stream separately.
func publishIndividualStreams(ctx context.Context, tc tools.ToolContext, streams []*agentStreamStage) ([]sourceeffect.Completion, error) {
	completions := make([]sourceeffect.Completion, len(streams))
	for i, stream := range streams {
		completions[i].Attempted = true
		result, err := stream.publish(ctx, tc)
		completions[i].Result = result
		completions[i].Err = finishAgentMutation(ctx, tc, stream.mutation, stream.journal, err)
		if completions[i].Err != nil {
			return completions, completions[i].Err
		}
	}
	return completions, nil
}

// Commit publishes and settles one attributed stream.
func (s *agentStreamStage) Commit(ctx context.Context, tc tools.ToolContext) (fseffect.Result, error) {
	result, err := s.publish(ctx, tc)
	return result, finishAgentMutation(ctx, tc, s.mutation, s.journal, err)
}
