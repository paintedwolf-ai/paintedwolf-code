package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// RootSpec identifies one attached project folder for inventory reconciliation.
type RootSpec struct {
	BranchID sourcebranch.ID
	ID       string
	Path     string
}

// cleanRootPath is the canonical spelling snapshots key a root by.
func cleanRootPath(path string) string {
	return filepath.Clean(strings.TrimSpace(path))
}

type observedFile struct {
	rootID string
	path   string
	kind   string
	sha    string
	bytes  []byte
	size   int64
}

// observationCause links drift to its batch and optional ref movement and command window.
type observationCause struct {
	actor           *Contributor
	batchID         string
	gitTransitionID string
	window          *openCommandWindow
	// inDoubt means no window claims the drift, though a command may have made it.
	inDoubt bool
}

// apply stamps the cause onto one record; a window lends its chat affiliation
// so the effect answers the turn and session lenses.
func (c observationCause) apply(in RecordInput) RecordInput {
	in.BatchID = c.batchID
	in.GitTransitionID = c.gitTransitionID
	in.Origin = api.SourceChangeOriginExternal
	in.CaptureQuality = string(sourcesnapshot.CaptureReconciled)
	if c.actor != nil {
		in.Cause = CauseGitOperation
		in.Origin = c.actor.Origin
		in.SessionID, in.Turn = c.actor.SessionID, c.actor.Turn
		in.ToolCallID, in.ToolName = c.actor.ToolCallID, c.actor.ToolName
		in.JobID = c.actor.JobID
		return in
	}
	if c.window == nil {
		in.Cause = CauseFilesystemReconcile
		if c.inDoubt {
			in.Cause = CauseUnclaimedCommand
		}
		in.ActorLabel = "Outside app"
		return in
	}
	in.Cause = CauseCommandWindow
	in.CommandWindowID = c.window.id
	in.SessionID = c.window.sessionID
	in.JobID = c.window.jobID
	in.Turn = c.window.turn
	in.ToolCallID = c.window.toolCallID
	in.ToolName = c.window.toolName
	return in
}

func (s *Inventory) hasTrackingCheckpoint(ctx context.Context, projectID string) (bool, error) {
	_, err := s.queries.FindSourceCheckpointByKind(ctx, db.FindSourceCheckpointByKindParams{
		ProjectID: projectID, Kind: CheckpointTracking,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// recordObservation rechecks the observed head before committing its drift.
func (s *Inventory) recordObservation(ctx context.Context, projectID string, head db.SourceBranchHeads, after *observedFile, transactionID string, cause observationCause) (bool, error) {
	prepared, err := s.prepareObservation(ctx, projectID, pathDrift{head: head, observed: after}, transactionID, cause)
	if err != nil {
		return false, err
	}
	return s.commitObservation(ctx, prepared)
}

func (s *Inventory) commitObservation(ctx context.Context, prepared *preparedObservation) (bool, error) {
	defer prepared.recording.Close()
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, err := s.writer.mutationObservationScope(ctx, tx, prepared.projectID)
	if err != nil {
		return false, err
	}
	landed, err := prepared.commit(ctx, tx, scope)
	if err != nil || !landed {
		return landed, err
	}
	return true, tx.Commit()
}

type preparedObservation struct {
	projectID string
	head      db.SourceBranchHeads
	movedTo   *MovedTo
	recording PreparedRecording
}

func (s *Inventory) prepareObservation(ctx context.Context, projectID string, drift pathDrift, transactionID string, cause observationCause) (*preparedObservation, error) {
	head, after := drift.head, drift.observed
	op := api.SourceChangeOpWrite
	var afterBytes []byte
	afterSHA := ""
	if after == nil {
		op = api.SourceChangeOpDelete
	} else {
		afterBytes = after.bytes
		afterSHA = after.sha
		if api.SourceVersionState(head.State) == api.SourceVersionStateAbsent || head.VersionID == "" && head.ContentSha256 == "" {
			op = api.SourceChangeOpCreate
		}
	}
	var beforeBytes []byte
	if head.ContentSha256 != "" {
		if raw, ok, err := s.retention.readVerifiedBlob(ctx, head.ContentSha256); err != nil {
			return nil, err
		} else if ok {
			beforeBytes = raw
		}
	}
	in := cause.apply(RecordInput{
		RecordLocation: RecordLocation{RootID: head.RootID, Path: head.Path, EntryKind: func() string {
			if after != nil && after.kind != "" {
				return after.kind
			}
			if api.SourceVersionState(head.State) == api.SourceVersionStateLink {
				return EntryKindLink
			}
			return EntryKindFile
		}()},
		ProjectID: projectID, BranchID: sourcebranch.ID(head.BranchID), FileID: head.FileID,
		Op: op, BeforeSHA256: head.ContentSha256, AfterSHA256: afterSHA,
		Before: beforeBytes, After: afterBytes, BeforeSize: int64(len(beforeBytes)),
		AfterSize: func() int64 {
			if after == nil {
				return 0
			}
			return after.size
		}(),
		OperationID: transactionID,
	})
	if drift.movedTo != nil {
		in = movedInput(in, *drift.movedTo)
	}
	recording, err := s.writer.prepare(ctx, []RecordInput{in})
	if err != nil {
		return nil, err
	}
	return &preparedObservation{projectID: projectID, head: head, movedTo: drift.movedTo, recording: recording}, nil
}

func (p *preparedObservation) commit(ctx context.Context, tx *sql.Tx, scope MutationObservationScope) (bool, error) {
	if scope != nil && scope.Pending(sourcebranch.ID(p.head.BranchID), p.head.RootID, p.head.Path) {
		return false, nil
	}
	if scope != nil && p.movedTo != nil && scope.Pending(p.movedTo.BranchID, p.movedTo.RootID, p.movedTo.Path) {
		return false, nil
	}
	if p.movedTo != nil {
		// The save writes the file again at the place it left, so the document stays.
		saving, err := db.UnfinishedSaveAt(ctx, tx, db.EditorPlace{ProjectID: p.projectID, BranchID: p.head.BranchID, RootID: p.head.RootID, Path: p.head.Path})
		if err != nil || saving {
			return false, err
		}
	}
	current, err := db.New(tx).GetSourceBranchHeadByFile(ctx, db.GetSourceBranchHeadByFileParams{ProjectID: p.projectID, BranchID: p.head.BranchID, FileID: p.head.FileID})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	head := p.head
	if current.State != head.State || current.ContentSha256 != head.ContentSha256 || current.VersionID != head.VersionID || current.Ordinal != head.Ordinal {
		return false, nil
	}
	_, err = p.recording.CommitTx(ctx, tx)
	return err == nil, err
}

// recordWindowAdmissions lands a window's admitted files as one operation per
// git cause.
func (s *Inventory) recordWindowAdmissions(ctx context.Context, inputs []RecordInput) (int, error) {
	if len(inputs) == 0 {
		return 0, nil
	}
	byCause := make(map[string][]RecordInput)
	order := make([]string, 0, 2)
	for _, in := range inputs {
		if _, seen := byCause[in.GitTransitionID]; !seen {
			order = append(order, in.GitTransitionID)
		}
		byCause[in.GitTransitionID] = append(byCause[in.GitTransitionID], in)
	}
	recorded := 0
	for _, key := range order {
		batch := byCause[key]
		landed, err := s.recordObservedBatch(ctx, batch)
		if err != nil {
			return recorded, err
		}
		recorded += landed
	}
	return recorded, nil
}

func (s *Inventory) recordObservedBatch(ctx context.Context, inputs []RecordInput) (int, error) {
	if len(inputs) == 0 {
		return 0, nil
	}
	prepared, err := s.writer.prepare(ctx, inputs)
	if err != nil {
		return 0, err
	}
	defer prepared.Close()
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, err := s.writer.mutationObservationScope(ctx, tx, inputs[0].ProjectID)
	if err != nil {
		return 0, err
	}
	recorded, err := prepared.commitObserved(ctx, tx, scope)
	if err != nil || recorded == 0 {
		return recorded, err
	}
	return recorded, tx.Commit()
}
