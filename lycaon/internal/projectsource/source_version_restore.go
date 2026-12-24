package projectsource

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// SourceVersions verifies retained states before mutation admission.
type SourceVersions struct {
	recovery *sourceRecovery
	history  SourceHistoryReader
	tracker  sourceledger.FileTracker
	recorder SourceMutationRecorder
	execute  func(context.Context, string, string, string, sourceeffect.Memory, func() (*sourceMutationPlan, error)) (json.RawMessage, error)
}

// SourceVersionRestoreRequest selects the state to make current.
type SourceVersionRestoreRequest struct {
	Version sourceledger.RestorableVersion
	// GitObject names the commit or blob holding content no version retains.
	GitObject string
	// FileID is empty when the caller knows the file only by its path.
	FileID    string
	RootID    string
	Path      string
	Base      api.SourceTip
	SessionID string
	Turn      int
}

// SourceVersionRestoreResult reports the new working-file state.
// PreviousVersionID is restorable: a restore that could not be undone is refused.
type SourceVersionRestoreResult struct {
	VersionID         string
	PreviousVersionID string
	FileID            string
	RootID            string
	Path              string
	State             api.SourceTipState
	SHA256            string
	Changed           bool
}

// RestoreVersion makes a retained state current and records its provenance.
func (s *SourceVersions) Restore(
	ctx context.Context,
	operationID string,
	p ProjectSource,
	req SourceVersionRestoreRequest,
) (*SourceVersionRestoreResult, error) {
	memory, err := newSourceOperationMemory()
	if err != nil {
		return nil, err
	}

	if p == nil || len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	if req.Version.ProjectID != p.SourceID() || req.Version.FileID != req.FileID ||
		(req.Version.ID != "" && req.FileID == "") {
		return nil, sourceledger.ErrHistoryNotFound
	}
	if req.Version.State != api.SourceVersionStateContent &&
		req.Version.State != api.SourceVersionStateAbsent {
		return nil, sourceledger.ErrVersionUnavailable
	}
	if req.Version.State == api.SourceVersionStateContent &&
		(req.Version.SHA256 == "" || textfile.SHA256(req.Version.Content) != req.Version.SHA256) {
		return nil, sourceledger.ErrVersionUnavailable
	}

	digest, err := sourceMutationDigest(struct {
		ProjectID, VersionID, GitObject, FileID, RootID, Path, BaseState, BaseSHA256, SessionID string
		Turn                                                                                    int
	}{
		p.SourceID(), req.Version.ID, req.GitObject, req.FileID, req.RootID, req.Path,
		string(req.Base.State), strings.ToLower(strings.TrimSpace(req.Base.Sha256)),
		req.SessionID, req.Turn,
	})
	if err != nil {
		return nil, err
	}
	response, err := s.execute(ctx, operationID, p.SourceID(), digest, memory, func() (*sourceMutationPlan, error) {
		return s.prepareSourceVersionRestore(ctx, operationID, p, req, memory)
	})
	if err != nil {
		return nil, err
	}
	var result SourceVersionRestoreResult
	if err := json.Unmarshal(response, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (s *SourceVersions) prepareSourceVersionRestore(
	ctx context.Context,
	operationID string,
	p ProjectSource,
	req SourceVersionRestoreRequest,
	memory sourceeffect.Memory,
) (*sourceMutationPlan, error) {
	baseState := req.Base.State
	if baseState != api.SourceTipStateContent && baseState != api.SourceTipStateAbsent {
		return nil, ErrSourcePathInvalid
	}
	if baseState == api.SourceTipStateContent && strings.TrimSpace(req.Base.Sha256) == "" {
		return nil, ErrSourcePathInvalid
	}

	var plan *sourceMutationPlan
	var err error
	if baseState == api.SourceTipStateAbsent {
		plan, err = prepareRestoreOverAbsent(p, req)
	} else {
		plan, err = prepareRestoreOverContent(ctx, operationID, p, req, memory)
	}
	if err != nil {
		return nil, err
	}
	if plan.Kind == "delete" {
		if err := s.recovery.captureRecovery(ctx, plan, plan.AbsPath, memory); err != nil {
			return nil, err
		}
	}
	plan.DerivedFromVersionID = req.Version.ID
	plan.Cause = sourceledger.CauseVersionRestore
	if req.GitObject != "" {
		plan.Cause = sourceledger.CauseCommitRestore
	}
	plan.SessionID, plan.Turn = req.SessionID, req.Turn
	base, err := s.retainRestoreBase(ctx, p, req, plan)
	if err != nil {
		return nil, err
	}
	plan.FileID = base.FileID
	result := SourceVersionRestoreResult{
		VersionID: req.Version.ID, FileID: base.FileID,
		PreviousVersionID: base.VersionID,
		RootID:            plan.RootID, Path: plan.Path,
		State: api.SourceTipState(req.Version.State), SHA256: req.Version.SHA256,
		Changed: plan.Changed,
	}
	plan.Response, err = json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// retainRestoreBase makes the state being replaced a restorable version.
func (s *SourceVersions) retainRestoreBase(
	ctx context.Context,
	p ProjectSource,
	req SourceVersionRestoreRequest,
	plan *sourceMutationPlan,
) (sourceledger.BranchHead, error) {
	if s.recorder == nil {
		return sourceledger.BranchHead{FileID: req.FileID}, nil
	}
	absent := req.Base.State == api.SourceTipStateAbsent
	if plan.BeforeSize > sourceblob.MaxRevisionContentBytes {
		return sourceledger.BranchHead{}, sourceledger.ErrVersionUnavailable
	}
	head, err := s.restoreBaseHead(ctx, p, req.FileID, plan, absent)
	if errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return s.trackRestoreBase(ctx, p, req.FileID, plan, absent)
	}
	if err != nil {
		return sourceledger.BranchHead{}, err
	}
	if head.RootID != plan.RootID || head.Path != plan.Path {
		return sourceledger.BranchHead{}, ErrSourceWriteConflict
	}
	matches := absent && head.State == api.SourceVersionStateAbsent ||
		!absent && head.State == api.SourceVersionStateContent && head.SHA256 == plan.BaseSHA256
	if matches {
		_, err := s.history.ReadRestorableVersion(ctx, p.SourceID(), head.VersionID)
		if err == nil || !errors.Is(err, sourceledger.ErrVersionUnavailable) {
			return head, err
		}
	}
	record := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: plan.RootID, Path: plan.Path, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      p.SourceID(), FileID: head.FileID,
		Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginExternal,
		BeforeSHA256: head.SHA256,
		AfterSHA256:  plan.BaseSHA256, After: plan.Before, AfterSize: plan.BeforeSize,
		Cause: sourceledger.CauseVersionRestoreBase,
	}
	if absent {
		record.Op = api.SourceChangeOpDelete
	}
	if err := s.recorder.Record(ctx, record); err != nil {
		return sourceledger.BranchHead{}, err
	}
	head, err = s.history.ResolveHeadByFile(ctx, p.SourceID(), sourcebranch.Trunk, head.FileID)
	if err != nil {
		return sourceledger.BranchHead{}, err
	}
	_, err = s.history.ReadRestorableVersion(ctx, p.SourceID(), head.VersionID)
	return head, err
}

// restoreBaseHead finds the file's recorded state, by identity or by path.
func (s *SourceVersions) restoreBaseHead(ctx context.Context, p ProjectSource, fileID string, plan *sourceMutationPlan, absent bool) (sourceledger.BranchHead, error) {
	if fileID != "" {
		return s.history.ResolveHeadByFile(ctx, p.SourceID(), sourcebranch.Trunk, fileID)
	}
	head, err := s.history.ResolveHead(ctx, p.SourceID(), sourcebranch.Trunk, plan.RootID, plan.Path)
	if !absent || !errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return head, err
	}
	deleted, err := s.history.ResolveDeletedPath(ctx, p.SourceID(), sourcebranch.Trunk, plan.RootID, plan.Path)
	if err != nil {
		return sourceledger.BranchHead{}, err
	}
	return s.history.ResolveHeadByFile(ctx, p.SourceID(), sourcebranch.Trunk, deleted.FileID)
}

// trackRestoreBase starts the history of a file the trunk has not recorded.
func (s *SourceVersions) trackRestoreBase(ctx context.Context, p ProjectSource, fileID string, plan *sourceMutationPlan, absent bool) (sourceledger.BranchHead, error) {
	tracked, err := s.tracker.TrackFile(ctx, sourceledger.TrackInput{
		ProjectID: p.SourceID(), RootID: plan.RootID, Path: plan.Path, FileID: fileID, Absent: absent,
		SHA256: plan.BaseSHA256, Content: plan.Before, Size: plan.BeforeSize,
	})
	if err != nil {
		return sourceledger.BranchHead{}, err
	}
	_, err = s.history.ReadRestorableVersion(ctx, p.SourceID(), tracked.VersionID)
	return sourceledger.BranchHead{FileID: tracked.FileID, VersionID: tracked.VersionID}, err
}

func prepareRestoreOverAbsent(
	p ProjectSource,
	req SourceVersionRestoreRequest,
) (*sourceMutationPlan, error) {
	abs, rel, err := resolveFreeSourcePath(p, req.RootID, req.Path)
	if err != nil {
		if errors.Is(err, ErrSourceExists) {
			return nil, ErrSourceWriteConflict
		}
		return nil, err
	}
	root, err := selectSingleSourceRoot(p, req.RootID)
	if err != nil {
		return nil, err
	}
	plan := &sourceMutationPlan{
		sourceMutationRecovery:    sourceMutationRecovery{NativeTrash: &sourceTrashRecovery{}},
		sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID()},
		Kind:                      "create",
		RootID:                    root.ID,
		RootPath:                  root.Path,
		Path:                      rel,
		AbsPath:                   abs,
		EntryKind:                 SourceEntryFile,
		CreateParents:             true,
	}
	if req.Version.State == api.SourceVersionStateAbsent {
		plan.Kind = "write"
		return plan, nil
	}
	plan.After = append([]byte(nil), req.Version.Content...)
	plan.AfterSHA = req.Version.SHA256
	plan.AfterSize = int64(len(plan.After))
	plan.Changed = true
	return plan, nil
}

func prepareRestoreOverContent(
	ctx context.Context,
	operationID string,
	p ProjectSource,
	req SourceVersionRestoreRequest,
	memory sourceeffect.Memory,
) (*sourceMutationPlan, error) {
	root, abs, rel, err := locateLifecycleSource(p, req.RootID, req.Path)
	if errors.Is(err, ErrSourceNotFound) {
		return nil, ErrSourceWriteConflict
	}
	if err != nil {
		return nil, err
	}
	before, err := sourceHistoryEvidence(ctx, abs)
	if err != nil {
		return nil, err
	}
	if before.entryKind != SourceEntryFile || before.sha256 != strings.ToLower(strings.TrimSpace(req.Base.Sha256)) {
		return nil, ErrSourceWriteConflict
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrSourceWriteConflict
	}
	if req.Version.State == api.SourceVersionStateAbsent {
		treeSHA, _, fingerprintErr := sourceTreeFingerprint(ctx, abs, memory)
		if fingerprintErr != nil {
			return nil, fingerprintErr
		}
		return &sourceMutationPlan{
			sourceMutationContent:     sourceMutationContent{Before: before.content, BaseSHA256: before.sha256, BeforeSize: before.size},
			sourceMutationRecovery:    sourceMutationRecovery{RecoveryID: operationID, TreeSHA: treeSHA, Disposal: sourceDisposalTrash},
			sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID()},
			Kind:                      "delete",
			RootID:                    root.ID,
			RootPath:                  root.Path,
			Path:                      rel,
			AbsPath:                   abs,
			EntryKind:                 SourceEntryFile,
			Changed:                   true,
		}, nil
	}
	changed := before.sha256 != req.Version.SHA256
	return &sourceMutationPlan{
		sourceMutationContent:     sourceMutationContent{Before: before.content, BaseSHA256: before.sha256, BeforeSize: before.size, After: append([]byte(nil), req.Version.Content...), AfterSHA: req.Version.SHA256, AfterSize: int64(len(req.Version.Content))},
		sourceMutationAttribution: sourceMutationAttribution{ProjectID: p.SourceID(), WorkspaceID: p.WorkspaceID()},
		Kind:                      "write",
		RootID:                    root.ID,
		RootPath:                  root.Path,
		Path:                      rel,
		AbsPath:                   abs,
		EntryKind:                 SourceEntryFile,
		Changed:                   changed,
	}, nil
}
