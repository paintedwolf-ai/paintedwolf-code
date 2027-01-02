package native

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type mutationTarget struct {
	Abs       string
	Location  fseffect.Location
	noReplace bool
	// MovedTo is where the entry was copied when its removal ends a move.
	MovedTo string
	// Begin, when set, is called immediately before the first change on disk.
	Begin func()
	// Inside are the files of a folder whose own rules ask about its change.
	Inside []tools.FileChange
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

func applyAgentFile(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, after, before []byte, baseSHA256 string) error {
	return applyAgentFileAdmitted(ctx, tctx, checked, target, after, before, baseSHA256, nil)
}

// applyAgentFileAdmitted runs admit after review and the base check, just
// before the reviewed bytes commit, so pinned inputs cannot move during review.
func applyAgentFileAdmitted(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, after, before []byte, baseSHA256 string, admit func() error) error {
	if before == nil && baseSHA256 != "" {
		before = []byte{}
	}
	op := api.SourceChangeOpWrite
	if before == nil {
		op = api.SourceChangeOpCreate
	}
	mutation := agentMutation{Op: op, AbsPath: target.Abs, After: after, Before: before,
		BeforeSHA256: hashExistingBytes(before), AfterSHA256: textfile.SHA256(after), Replaces: !checked.Edits()}
	if err := mutation.admit(checked, false); err != nil {
		return err
	}
	var journal sourceeffect.Pending
	var delivery *secretcap.PreparedDelivery
	request := fseffect.ReplaceRequest{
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
			journal, err = prepareAgentMutation(ctx, tctx, checked, mutation, target.Location, fseffect.Location{}, false)
			if err != nil {
				return err
			}
			delivery, err = tctx.PrepareFileDelivery(ctx)
			if err != nil {
				return err
			}
			return checkAgentMutationPolicies(ctx, tctx, mutation)
		},
	}
	result, err := publishReplacement(ctx, tctx, target.Abs, func() (fseffect.Result, error) {
		return fseffect.Replace(request)
	}, func() { delivery.Commit(ctx) })
	return committedWriteError(result, finishAgentMutation(ctx, tctx, mutation, journal, &result.Publication, err))
}

// WriteFzfHistory publishes one fzf --history revision through the attributed
// workspace write door: profile and worker write scope, review, journal and
// policy checks, then mutation recording and change notification. The history
// base and live session authority are rechecked immediately before commit.
// The write settles inside the fzf session, so scope denials map as a
// program's do.
func WriteFzfHistory(ctx context.Context, tctx tools.ToolContext, w fzfhost.HistoryWrite) error {
	target := w.Target
	if err := assertResolvedProfileWriteScope(ctx, w.Boundary, tctx, target, target.DisplayPath, w.Tool); err != nil {
		return ProgramWriteScopeReject(ctx, w.Boundary, tctx, tctx.ProfileID(), w.Tool, err)
	}
	// The new history holds the earlier lines and one more.
	_, err := applyAgentStream(ctx, tctx, sourceview.Edited(target.Abs), agentStreamRequest{
		Target: resolvedMutationTarget(target),
		Source: bytes.NewReader(w.Content),
		Mode:   newEntryMode(w.Mode),
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if err := verifyRawBase(current, target.DisplayPath, w.BaseSHA256); err != nil {
				return err
			}
			return w.Admit()
		},
	})
	if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.TextWriteConflict {
		return fzfhost.ErrHistoryChanged
	}
	if err != nil {
		return err
	}
	projectpaths.RecordResolvedMutation(ctx, tctx, target)
	afterSuccessfulMutationResolved(ctx, tctx, target)
	return nil
}

// newEntryMode is a request's creation mode; zero leaves the ordinary mode.
func newEntryMode(mode os.FileMode) *os.FileMode {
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
	BeforeCommit func(fseffect.Target, fseffect.Result) error
	// ReviewContent holds the staged content for the content rules; nil when the
	// caller already reviewed it as text.
	ReviewContent contentReviewer
}

func applyAgentStream(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, req agentStreamRequest) (fseffect.Result, error) {
	stage, result, err := stageAgentStream(ctx, tctx, checked, req)
	if err != nil {
		return result, err
	}
	defer stage.Close()
	return stage.Commit(ctx, tctx)
}

func stageAgentStream(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, req agentStreamRequest) (*agentStreamStage, fseffect.Result, error) {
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
	stage := &agentStreamStage{request: req, releaseWorking: releaseWorking, copyBuffer: req.CopyBuffer}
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
	if !checked.Makes() {
		var err error
		before, err = captureAgentFileAt(req.Target.Location, ctx, req.Memory, true)
		if err != nil {
			return nil, fseffect.Result{}, err
		}
	}
	op := api.SourceChangeOpWrite
	if !before.exists {
		op = api.SourceChangeOpCreate
	}
	stage.releaseBefore = before.release
	stage.mutation = agentMutation{Memory: req.Memory, Op: op, AbsPath: req.Target.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, Replaces: !checked.Edits()}
	mutation := &stage.mutation
	if err := mutation.admit(checked, false); err != nil {
		return nil, fseffect.Result{}, err
	}
	stage.captured = revisionCapture{ctx: ctx, memory: req.Memory}
	captured := &stage.captured
	mode := os.FileMode(0o644)
	if req.Mode != nil {
		mode = *req.Mode
	}
	replacement, result, err := fseffect.StageReplace(fseffect.ReplaceRequest{
		Location: req.Target.Location, Source: io.TeeReader(req.Source, captured), Mode: mode, PreserveMode: !checked.Makes(), NoReplace: checked.Makes(), CopyBuffer: stage.copyBuffer,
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
				reserved := int64(16<<10) + 6*int64(len(mutation.Before)+len(mutation.After)) + 8*int64(len(req.Target.Abs)+len(req.Target.Location.Root)+len(req.Target.Location.Rel))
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
			reportMutationIntent(tctx, *mutation, req.Target.Location, fseffect.Location{}, operation)
			err := req.ReviewContent.review(ctx, before, staged)
			if err == nil {
				err = reviewHeldAgentMutation(ctx, tctx, *mutation, req.Target.Location, target)
			}
			if err != nil {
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
			if err := ensureIgnoreOverlayFormat(req.Target.Location); err != nil {
				return err
			}
			if err := verifyHeldMutationSnapshot(ctx, req.Target.Location, target, mutation.BeforeSHA256); err != nil {
				return err
			}
			if err := setAsideUnversionedFile(ctx, tctx, checked, req.Target, mutation); err != nil {
				return err
			}
			var prepareErr error
			if !stage.batchPrepared {
				stage.journal, prepareErr = prepareAgentMutation(ctx, tctx, checked, *mutation, req.Target.Location, fseffect.Location{}, false)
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
func setAsideUnversionedFile(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, mutation *agentMutation) error {
	replaced, needed, err := unversionedReplacement(ctx, tctx, target, *mutation)
	if err != nil || !needed {
		return err
	}
	if replaced.Unrecoverable {
		if err := reviewAgentMutation(ctx, tctx, replaced, target.Location, fseffect.Location{}, true); err != nil {
			return err
		}
	}
	if err := discardAgentEntry(ctx, tctx, checked, target, replaced); err != nil {
		return fmt.Errorf("set aside replaced file: %w", err)
	}
	mutation.Op, mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize = api.SourceChangeOpCreate, nil, "", 0
	return nil
}

func removeAgentPath(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, kind fseffect.RemovalKind, base string, memory *toolcontract.ProgramMemory, onRemoved func(agentFileEvidence)) error {
	return removeAgentPathWithExpected(ctx, tctx, checked, target, kind, base, memory, nil, false, nil, nil, onRemoved)
}

func removeAgentPathDraft(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, kind fseffect.RemovalKind, memory *toolcontract.ProgramMemory, expected *toolcontract.ExecutionRevision, expectedLink bool, draft *agentFileEvidence, beforeRemove func() (agentFileEvidence, error)) error {
	return removeAgentPathWithExpected(ctx, tctx, checked, target, kind, "", memory, expected, expectedLink, draft, beforeRemove, nil)
}

func removeAgentPathWithExpected(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, kind fseffect.RemovalKind, base string, memory *toolcontract.ProgramMemory, expected *toolcontract.ExecutionRevision, expectedLink bool, draft *agentFileEvidence, beforeRemove func() (agentFileEvidence, error), onRemoved func(agentFileEvidence)) error {
	display := ""
	if expected != nil {
		display = expected.Path
	}
	if display == "" {
		display = filepath.ToSlash(target.Location.Rel)
	}
	var (
		before agentFileEvidence
		err    error
	)
	if draft != nil {
		before = *draft
	} else {
		before, err = captureRemovedEntry(ctx, target.Location, memory, true)
		if err != nil {
			if expected != nil && os.IsNotExist(err) {
				return &ExecutionRevisionConflict{Path: display, Pinned: *expected, Cause: err}
			}
			return err
		}
		if before.release != nil {
			defer before.release()
		}
		if expected != nil {
			if before.isDir || before.isLink != expectedLink || before.sha256 != expected.ContentSHA256 || before.size != expected.ContentBytes {
				return &ExecutionRevisionConflict{
					Path:    display,
					Pinned:  *expected,
					Current: currentDiskRevision(expected.Role, expected.RootID, expected.Path, before.sha256, before.size),
				}
			}
		}
	}
	mutation := agentMutation{Memory: memory, Begin: target.Begin, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, MovedToAbsPath: target.MovedTo,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, BeforeFromDraft: draft != nil, IsDir: before.isDir, IsLink: before.isLink}
	if draft == nil && kind != 0 {
		if !before.exists || mutation.removalKind() != kind || (base != "" && base != before.sha256) {
			if kind == fseffect.RemoveFolder {
				return syscall.ENOTDIR
			}
			return errMutationSnapshotMoved
		}
	}
	if draft == nil {
		if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
			return err
		}
	}

	reportMutationIntent(tctx, mutation, target.Location, fseffect.Location{}, api.AgentIntentOperationDelete)
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, mutation.Unrecoverable); err != nil {
		return err
	}
	if beforeRemove != nil {
		saved, saveErr := beforeRemove()
		if saveErr != nil {
			return saveErr
		}
		if saved.release != nil {
			defer saved.release()
		}
		before = saved
		mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize, mutation.BeforeFromDraft = saved.content, saved.sha256, saved.size, false
		if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
			return err
		}
		if mutation.Unrecoverable {
			if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, true); err != nil {
				return err
			}
		}
	}
	if err := discardAgentEntry(ctx, tctx, checked, target, mutation); err != nil {
		return err
	}
	tctx.RemovedPath(target.Abs)
	if onRemoved != nil {
		onRemoved(before)
	}
	return nil
}

// prepareRemoval describes the removal of one entry. The caller releases the
// evidence, also after an error.
func prepareRemoval(ctx context.Context, tctx tools.ToolContext, target mutationTarget, memory *toolcontract.ProgramMemory) (agentMutation, agentFileEvidence, error) {
	before, err := captureRemovedEntry(ctx, target.Location, memory, true)
	if err != nil {
		return agentMutation{}, agentFileEvidence{}, err
	}
	mutation := agentMutation{Memory: memory, Begin: target.Begin, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir, IsLink: before.isLink}
	if !before.exists {
		return mutation, before, nil
	}
	return mutation, before, measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel)
}

// discardAgentEntry uses the attached root's reviewed recovery plan;
// outside attached roots it removes the entry through the scoped effect door.
func discardAgentEntry(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, target mutationTarget, mutation agentMutation) error {
	if err := mutation.admit(checked, false); err != nil {
		return err
	}
	if (mutation.IsDir && mutation.RemovalIdentity == "") || (!mutation.IsDir && mutation.BeforeSHA256 == "") {
		return errMutationSnapshotMoved
	}
	if removal, ok := recoverableRemoval(tctx, mutation); ok {
		if err := checkAgentMutationPolicies(ctx, tctx, mutation); err != nil {
			return err
		}
		mutation.begin()
		operationID, err := tctx.Source.SourceMutations.RemoveEntry(ctx, removal)
		if tctx.Effects.Out != nil && operationID != "" {
			tctx.Effects.Out.OwnerRef = operationID
		}
		var unavailable *sourceeffect.RecoveryUnavailableError
		if !mutation.Unrecoverable && errors.As(err, &unavailable) {
			if reviewErr := reviewUnavailableRemoval(ctx, tctx, target, &mutation); reviewErr != nil {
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
	journal, err := prepareAgentMutation(ctx, tctx, checked, mutation, target.Location, fseffect.Location{}, false)
	if err != nil {
		return err
	}
	if mutation.Recursive {
		return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
			return entryOutcome(fseffect.RemoveTreeGuarded(target.Location, mutation.RemovalIdentity))
		})
	}
	if mutation.IsDir {
		return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
			return entryOutcome(removeEmptyFolderGuarded(target.Location, mutation.RemovalIdentity))
		})
	}
	remove := fseffect.RemoveRequest{Kind: mutation.removalKind(), Location: target.Location}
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
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
		return publicationOutcome(fseffect.Remove(remove))
	})
}

// removeEmptyFolderGuarded removes an empty directory only if it still has the
// reviewed identity and no children have appeared since inspection.
func removeEmptyFolderGuarded(loc fseffect.Location, expected string) error {
	info, err := os.Lstat(filepath.Join(loc.Root, loc.Rel))
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return syscall.ENOTDIR
	}
	return fseffect.TreeRemoval{
		Entries: map[string]fseffect.TreeEntry{
			".": {Rel: ".", Kind: "dir", Mode: info.Mode().Perm()},
		},
	}.Remove(loc, expected)
}

// ordinaryDirMode is what a directory gets, less the umask, when nobody names
// a mode for it.
const ordinaryDirMode os.FileMode = 0o755

// mkdirAgentPath creates a directory and its missing parents. A named mode is
// that directory's alone and exact; nil gives it the ordinary one.
func mkdirAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode *os.FileMode) (int, error) {
	return mkdirAgentPathMode(ctx, tctx, target, mode, true)
}

// mkdirAgentPathWithUmask creates a directory and its missing parents, applying
// the process umask to any named mode (as os.mkdir does).
func mkdirAgentPathWithUmask(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode *os.FileMode) (int, error) {
	return mkdirAgentPathMode(ctx, tctx, target, mode, false)
}

func mkdirAgentPathMode(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode *os.FileMode, exact bool) (int, error) {
	_, statErr := os.Lstat(target.Abs)
	if statErr == nil {
		return fseffect.MkdirAll(target.Location, ordinaryDirMode)
	}
	if !os.IsNotExist(statErr) {
		return 0, statErr
	}
	mutation := agentMutation{Begin: target.Begin, Op: api.SourceChangeOpCreate, AbsPath: target.Abs, IsDir: true}
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false); err != nil {
		return 0, err
	}
	journal, err := prepareAgentMutation(ctx, tctx, sourceview.NewEntry(target.Abs), mutation, target.Location, fseffect.Location{}, false)
	if err != nil {
		return 0, err
	}
	var created int
	effectErr := applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
		var err error
		created, err = makeDirectory(fseffect.MkdirAll, target.Location, mode, exact)
		if created == 0 {
			return writeUnchanged, err
		}
		return entryOutcome(err)
	})
	return created, effectErr
}

func makeDirectory(mkdir func(fseffect.Location, os.FileMode) (int, error), loc fseffect.Location, mode *os.FileMode, exact bool) (int, error) {
	if mode == nil {
		return mkdir(loc, ordinaryDirMode)
	}
	parents, err := mkdir(fseffect.Location{Root: loc.Root, Rel: filepath.Dir(loc.Rel)}, ordinaryDirMode)
	if err != nil {
		return parents, err
	}
	created, err := mkdir(loc, *mode)
	if created == 0 || !exact {
		return parents + created, err
	}
	// A folder that was made but not confirmed gets its mode as well, because a
	// second call finds the folder and leaves it as it is.
	_, modeErr := fseffect.UpdateMode(fseffect.ModeUpdateRequest{Location: loc, Update: func(os.FileMode) os.FileMode { return *mode }})
	return parents + created, errors.Join(err, modeErr)
}

// entryRename is what a rename did, also when it failed.
type entryRename struct {
	displaced fseffect.Outcome // removal of what stood at the destination
	moved     fseffect.Outcome
}

type renameDraftState struct {
	identity     string
	after        agentFileEvidence
	before       agentFileEvidence
	fromDraftRev toolcontract.ExecutionRevision
	toDraftRev   toolcontract.ExecutionRevision
	hasFromDraft bool
	hasToDraft   bool
	releases     []func()
}

func (s *renameDraftState) releaseAll() {
	for _, fn := range s.releases {
		if fn != nil {
			fn()
		}
	}
}

func captureRenameInputs(ctx context.Context, tctx tools.ToolContext, from, to mutationTarget, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved) (renameDraftState, error) {
	var st renameDraftState
	if srcResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, srcResolved, anyDraftSize); draftErr != nil {
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasFromDraft = true
			st.fromDraftRev = draftRev
			st.after = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasFromDraft {
		var err error
		st.identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.after, err = captureAgentFileAt(from.Location, ctx, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.after.release)
	}
	if dstResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, dstResolved, anyDraftSize); draftErr != nil {
			st.releaseAll()
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasToDraft = true
			st.toDraftRev = draftRev
			st.before = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasToDraft {
		var err error
		st.before, err = captureRemovedEntry(ctx, to.Location, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.before.release)
	}
	return st, nil
}

// renameAgentEntryWithDrafts moves from over to. checked covers what to holds.
func renameAgentEntryWithDrafts(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, from, to mutationTarget, summary deleteTreeSummary, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved, saveAfterReview bool) (entryRename, error) {
	var done entryRename
	st, err := captureRenameInputs(ctx, tctx, from, to, memory, revisions, srcResolved, dstResolved)
	if err != nil {
		return done, err
	}
	defer st.releaseAll()
	identity, after, before := st.identity, st.after, st.before
	if to.noReplace && before.exists {
		return done, fseffect.ErrDestinationExists
	}
	hasFromDraft, fromDraftRev := st.hasFromDraft, st.fromDraftRev
	hasToDraft, toDraftRev := st.hasToDraft, st.toDraftRev
	beforeSize := before.size
	if (before.isDir && after.isDir) != (summary.identity != "") {
		return done, errMutationSnapshotMoved
	}
	if before.isDir {
		beforeSize = summary.bytes
	}
	mutation := agentMutation{Memory: memory, Begin: to.Begin, Inside: to.Inside, Op: api.SourceChangeOpRename, AbsPath: to.Abs, FromAbsPath: from.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize, BeforeFromDraft: hasToDraft,
		After: after.content, AfterSHA256: after.sha256, AfterSize: after.size, AfterFromDraft: hasFromDraft, IsDir: after.isDir}
	if err := mutation.admit(checked, false); err != nil {
		return done, err
	}
	reportMutationIntent(tctx, mutation, to.Location, from.Location, api.AgentIntentOperationMove)
	if err := reviewAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false); err != nil {
		return done, err
	}
	if hasFromDraft {
		if err := revisions.Verify(ctx, tctx, fromDraftRev); err != nil {
			return done, err
		}
		if err := SaveResolvedDrafts(ctx, tctx, srcResolved, false); err != nil {
			return done, err
		}
		identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			return done, err
		}
		savedAfter, readErr := captureAgentFileAt(from.Location, ctx, memory, true)
		if readErr != nil {
			return done, readErr
		}
		if savedAfter.release != nil {
			defer savedAfter.release()
		}
		if savedAfter.sha256 != fromDraftRev.ContentSHA256 {
			return done, &ExecutionRevisionConflict{
				Path:    srcResolved.DisplayPath,
				Pinned:  fromDraftRev,
				Current: currentDiskRevision(fromDraftRev.Role, fromDraftRev.RootID, fromDraftRev.Path, savedAfter.sha256, savedAfter.size),
			}
		}
		after = savedAfter
		mutation.After, mutation.AfterSHA256, mutation.AfterSize, mutation.AfterFromDraft = savedAfter.content, savedAfter.sha256, savedAfter.size, false
	} else if saveAfterReview && srcResolved.Abs != "" {
		if err := SaveResolvedDrafts(ctx, tctx, srcResolved, after.isDir); err != nil {
			return done, err
		}
	}
	if hasToDraft {
		if err := revisions.Verify(ctx, tctx, toDraftRev); err != nil {
			return done, err
		}
		if err := SaveResolvedDrafts(ctx, tctx, dstResolved, false); err != nil {
			return done, err
		}
		savedBefore, readErr := captureRemovedEntry(ctx, to.Location, memory, true)
		if readErr != nil {
			return done, readErr
		}
		if savedBefore.release != nil {
			defer savedBefore.release()
		}
		before = savedBefore
		beforeSize = before.size
		mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize, mutation.BeforeFromDraft = before.content, before.sha256, beforeSize, false
	} else if saveAfterReview && dstResolved.Abs != "" {
		if err := SaveResolvedDrafts(ctx, tctx, dstResolved, before.isDir); err != nil {
			return done, err
		}
	}
	// On a disk that ignores case, the entry at to can be from itself.
	replace := before.exists && strings.EqualFold(from.Abs, to.Abs) && sameEntry(from.Abs, to.Abs)
	if before.exists && before.isDir == after.isDir && !replace {
		// Preserve the replaced entry when native recovery is available.
		displaced := agentMutation{Memory: memory, Begin: to.Begin, Op: api.SourceChangeOpDelete, AbsPath: to.Abs,
			Before: before.content, BeforeSHA256: before.sha256, BeforeSize: beforeSize, IsDir: before.isDir, IsLink: before.isLink, RemovalIdentity: summary.identity, Recursive: before.isDir}
		if before.isDir {
			// The replaced folder is a removal of its own, with what it holds.
			folder := to
			folder.Inside = nil // The review of the move names these.
			removal, err := prepareTreeRemoval(ctx, tctx, folder, to.Location.Rel, summary, memory)
			defer func() { removal.release() }()
			if err != nil {
				return done, err
			}
			removal.mutation.Begin = to.Begin
			if displaced = removal.mutation; displaced.Repositories > 0 || displaced.Unrecoverable || len(removal.policies) > 0 {
				if err := removal.review(ctx, tctx, to.Location); err != nil {
					return done, err
				}
			}
		}
		if _, ok := recoverableRemoval(tctx, displaced); ok {
			if !before.isDir {
				if err := measureAgentRemoval(ctx, tctx, to, &displaced, to.Location.Rel); err != nil {
					return done, err
				}
				if displaced.Unrecoverable {
					if err := reviewAgentMutation(ctx, tctx, displaced, to.Location, fseffect.Location{}, true); err != nil {
						return done, err
					}
				}
			}
			err := discardAgentEntry(ctx, tctx, checked, to, displaced)
			done.displaced = fseffect.OutcomeOf(err)
			if err != nil {
				return done, fmt.Errorf("set aside replaced destination: %w", err)
			}
			mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize = nil, "", 0
		} else if !before.isDir {
			replace = true
		} else {
			if err := checkAgentMutationPolicies(ctx, tctx, displaced); err != nil {
				return done, err
			}
			displaced.begin()
			err := applyWorkerEffect(ctx, tctx, displaced, func() (writeOutcome, error) {
				return entryOutcome(fseffect.RemoveTreeGuarded(to.Location, summary.identity))
			})
			done.displaced = fseffect.OutcomeOf(err)
			if err != nil {
				return done, err
			}
		}
	}
	journal, err := prepareAgentMutation(ctx, tctx, checked, mutation, to.Location, from.Location, false)
	if err != nil {
		return done, err
	}
	err = applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
		if replace {
			return entryOutcome(fseffect.ReplaceByRelocateGuarded(from.Location, to.Location, identity))
		}
		return entryOutcome(fseffect.RelocateGuarded(from.Location, to.Location, identity))
	})
	done.moved = fseffect.OutcomeOf(err)
	return done, err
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
		ReviewedKind:     m.removalKind(),
		ReviewedIdentity: m.RemovalIdentity,
		ReviewedSHA256:   m.BeforeSHA256,
		ReviewedFiles:    m.ReviewedFiles,
		Recursive:        m.Recursive,
		Unrecoverable:    m.Unrecoverable,
		ReviewedSnapshot: m.RemovalSnapshot,
	}, true
}

func chmodAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mode os.FileMode) error {
	return applyAgentMetadataChange(ctx, tctx, target, fmt.Sprintf("Set file permissions to %04o.", mode.Perm()), sourceledger.ChangeClassPermissionChange, func() (writeOutcome, error) {
		result, err := fseffect.UpdateMode(fseffect.ModeUpdateRequest{
			Location: target.Location, Update: func(os.FileMode) os.FileMode { return mode },
		})
		if result.Before == result.After {
			return writeUnchanged, err
		}
		return writeCommitted, err
	})
}

// timesAgentPath sets access and modification times through the reviewed
// metadata path; a nil time is left unchanged.
func timesAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, access, modify *time.Time) error {
	return timesAgentPathChecked(ctx, tctx, target, access, modify, nil)
}

func timesAgentPathChecked(ctx context.Context, tctx tools.ToolContext, target mutationTarget, access, modify *time.Time, beforeCommit func(fseffect.Target) error) error {
	return applyAgentMetadataChange(ctx, tctx, target, timesDescription(access, modify), "", func() (writeOutcome, error) {
		result, err := fseffect.ChangeTimes(fseffect.TimesRequest{
			Location:     target.Location,
			Access:       access,
			Modify:       modify,
			BeforeCommit: beforeCommit,
		})
		if !result.Applied {
			return writeUnchanged, err
		}
		return writeCommitted, err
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

func chownAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, uid, gid int) error {
	return applyAgentMetadataChange(ctx, tctx, target, fmt.Sprintf("Set file owner to uid %d and gid %d.", uid, gid), "", func() (writeOutcome, error) {
		result, err := fseffect.ChangeOwnership(fseffect.OwnershipRequest{Location: target.Location, UID: uid, GID: gid})
		if !result.Applied {
			return writeUnchanged, err
		}
		return writeCommitted, err
	})
}

func applyAgentMetadataChange(ctx context.Context, tctx tools.ToolContext, target mutationTarget, metadataChange, changeClass string, apply func() (writeOutcome, error)) error {
	// Metadata belongs to the inode, which a hard link shares with names the
	// host cannot see or review.
	if info, err := os.Lstat(target.Abs); err == nil && info.Mode().IsRegular() && fspath.ObserveFile(info).Links > 1 {
		return &toolrejection.ToolReject{Code: policycode.MetadataTargetHardLinked, Data: map[string]any{"path": filepath.ToSlash(target.Location.Rel)}}
	}
	mutation, err := metadataMutation(ctx, target, metadataChange, changeClass)
	if err != nil {
		return err
	}
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, true); err != nil {
		return err
	}
	journal, err := prepareAgentMutation(ctx, tctx, sourceview.Kept(target.Abs), mutation, target.Location, fseffect.Location{}, true)
	if err != nil {
		return err
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, apply)
}

func metadataMutation(ctx context.Context, target mutationTarget, metadataChange, changeClass string) (agentMutation, error) {
	evidence, err := captureAgentFileAt(target.Location, ctx, nil, true)
	return agentMutation{Op: api.SourceChangeOpWrite, ChangeClass: changeClass, AbsPath: target.Abs,
		Before: evidence.content, BeforeSHA256: evidence.sha256, BeforeSize: evidence.size,
		After: evidence.content, AfterSHA256: evidence.sha256, AfterSize: evidence.size, IsDir: evidence.isDir, MetadataChange: metadataChange}, err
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
		plans = append(plans, sourceeffect.Plan{Record: record, Change: change, Target: stream.request.Target.Location})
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
	replacements := make([]*fseffect.Replacement, len(streams))
	for i, stream := range streams {
		replacements[i] = stream.replacement
	}
	// After the intents, so that the flush covers them too.
	fseffect.FlushTexts(replacements)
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
			bgCtx := context.WithoutCancel(ctx)
			tc.RecordCheckoutUsed(bgCtx, streams[i].mutation.AbsPath, cmp.Or(ids[i], tc.Identity.ToolCallID))
			recordAgentMutationPaths(bgCtx, tc, streams[i].mutation)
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
		completions[i].Err = finishAgentMutation(ctx, tc, stream.mutation, stream.journal, &result.Publication, err)
		if completions[i].Err != nil {
			return completions, completions[i].Err
		}
	}
	return completions, nil
}

// Commit publishes and settles one attributed stream.
func (s *agentStreamStage) Commit(ctx context.Context, tc tools.ToolContext) (fseffect.Result, error) {
	result, err := s.publish(ctx, tc)
	return result, committedWriteError(result, finishAgentMutation(ctx, tc, s.mutation, s.journal, &result.Publication, err))
}
