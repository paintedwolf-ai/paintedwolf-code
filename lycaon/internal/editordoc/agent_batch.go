package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

const maxEditBatchDocuments = 256

type editAcceptance struct {
	input    DocumentEdit
	document *Document
	project  *project.Project
	plan     *editPlan
	previous int64
	mutation *Mutation
	held     sourceledger.PreparedHeldEdit
}

// holdsAgentEdit reports an agent edit that cannot be saved over an outside
// change, so its text is retained for review. A person's stays their draft.
func (a *editAcceptance) holdsAgentEdit() bool {
	return a.input.PersonID == "" && a.document.Dirty && a.document.Diverged
}

// ApplyEdits validates all anchors before accepting any text. The
// accepted document heads and publication intents share one writer transaction.
// Results retain input order; publication failures belong to individual files.
func (a *AgentService) ApplyEdits(ctx context.Context, inputs []DocumentEdit) ([]*DocumentEditResult, error) {
	s := a.s
	if len(inputs) == 0 {
		return []*DocumentEditResult{}, nil
	}
	keys, err := editBatchKeys(inputs)
	if err != nil {
		return nil, err
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.lockDocuments(keys)
	defer unlock()
	batch, replays, err := s.planEditBatch(ctx, inputs)
	if err != nil {
		return nil, err
	}
	if replays {
		return s.replayEditBatch(ctx, batch)
	}
	defer func() {
		for _, item := range batch {
			if item.held != nil {
				item.held.Close()
			}
		}
	}()
	releases := make([]func(), 0, len(batch))
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for _, item := range batch {
		release, err := s.reserveDocumentSource(ctx, item.project, item.document)
		if err != nil {
			return nil, err
		}
		releases = append(releases, release)
	}
	for _, item := range batch {
		if err := s.prepareAcceptance(ctx, item); err != nil {
			s.recoverHistoryCapacity(ctx, item.document.ID, err)
			return nil, err
		}
	}
	if err := s.store.Tx(ctx, func(tx *sql.Tx) error {
		for _, item := range batch {
			if err := s.commitAcceptance(ctx, tx, item); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, item := range batch {
		s.changed(ctx, item.document, true)
	}
	results := make([]*DocumentEditResult, len(batch))
	for i, item := range batch {
		results[i] = s.publishAcceptance(ctx, item)
	}
	a.observeAcceptedAgentEditsWEA(batch, results)
	return results, nil
}

func editBatchKeys(inputs []DocumentEdit) ([]string, error) {
	if len(inputs) > maxEditBatchDocuments {
		return nil, errors.New("too many documents in one edit transaction")
	}
	keys := make([]string, 0, len(inputs))
	ids := make(map[string]bool, len(inputs))
	operations := make(map[string]bool, len(inputs))
	for _, in := range inputs {
		if strings.TrimSpace(in.OperationID) == "" || in.DocumentID == "" || ids[in.DocumentID] || operations[in.OperationID] || in.ProjectID != inputs[0].ProjectID {
			return nil, ErrOperationConflict
		}
		ids[in.DocumentID], operations[in.OperationID] = true, true
		keys = append(keys, in.DocumentID)
	}
	sort.Strings(keys)
	return keys, nil
}

func (b editBatchPlanner) planEditBatch(ctx context.Context, inputs []DocumentEdit) ([]*editAcceptance, bool, error) {
	s := b.s
	batch := make([]*editAcceptance, len(inputs))
	replays := 0
	for i, in := range inputs {
		d, err := s.checked(ctx, in.DocumentID, in.ProjectID)
		if err != nil {
			return nil, false, err
		}
		p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID)
		if err != nil {
			return nil, false, err
		}
		batch[i] = &editAcceptance{input: in, document: d, project: p}
		var digest string
		err = s.store.db.QueryRowContext(ctx, `SELECT input_digest FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, d.ID, in.OperationID).Scan(&digest)
		if err == nil {
			inputDigest, err := agentInputDigest(in)
			if err != nil {
				return nil, false, err
			}
			if digest != inputDigest {
				return nil, false, ErrOperationConflict
			}
			replays++
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}
	if replays > 0 {
		if replays != len(inputs) {
			return nil, false, ErrOperationConflict
		}
		return batch, true, nil
	}
	for _, item := range batch {
		if err := s.admitExecutionPin(ctx, item.document, item.input); err != nil {
			return nil, false, err
		}
		if item.input.ReviewedRevision != 0 && item.input.ReviewedRevision != item.document.Revision {
			return nil, false, ErrRevisionConflict
		}
		plan, err := s.planEdit(ctx, item.document, item.input)
		if err != nil {
			return nil, false, err
		}
		item.plan = plan
	}
	return batch, false, nil
}

func (b editBatchPlanner) replayEditBatch(ctx context.Context, batch []*editAcceptance) ([]*DocumentEditResult, error) {
	s := b.s
	results := make([]*DocumentEditResult, len(batch))
	for i, item := range batch {
		result, err := s.replayAgentEdit(ctx, item.document, item.input)
		if err != nil {
			return nil, err
		}
		results[i] = result
	}
	return results, nil
}

func (b editBatchPlanner) prepareAcceptance(ctx context.Context, item *editAcceptance) error {
	s := b.s
	d := item.document
	item.previous = d.Revision
	d.Draft, d.plannedEdits = item.plan.content, item.plan.edits
	d.Dirty = d.Draft != d.BaseContent || d.EOL != d.BaseEOL || d.MixedEOL != d.BaseMixedEOL
	d.Revision++
	d.UpdatedAt = time.Now().UTC()
	d.authorship = authorshipContext{sessionID: item.input.SessionID, turn: item.input.Turn, toolCallID: item.input.ToolCallID, toolName: item.input.ToolName}
	if err := s.prepareTextTransition(ctx, d, item.previous, item.input.textActor(), item.input.OperationID); err != nil {
		return err
	}
	if item.holdsAgentEdit() {
		var err error
		item.held, err = s.prepareRetainedAgentEdit(ctx, d, item.input)
		if err != nil {
			return err
		}
	}
	if d.Dirty && !d.Diverged {
		mutation, err := s.prepareSaveMutation(ctx, d, item.input.OperationID, item.input.saveActor())
		if err != nil {
			return err
		}
		item.mutation = mutation
	}
	return nil
}

func (b editBatchPlanner) commitAcceptance(ctx context.Context, tx *sql.Tx, item *editAcceptance) error {
	s := b.s
	d := item.document
	if item.holdsAgentEdit() {
		held, err := item.held.CommitTx(ctx, tx)
		if err != nil {
			return err
		}
		d.HeldAgentVersionID = held
	}
	if err := s.store.UpdateCASTx(ctx, tx, d, item.previous); err != nil {
		return err
	}
	if item.mutation != nil {
		if err := s.store.InsertMutationTx(ctx, tx, item.mutation); err != nil {
			return err
		}
	}
	if item.input.PersonID != "" {
		return nil
	}
	return recordAgentReceipt(ctx, tx, d.ID, item.input, d.HeldAgentVersionID, item.mutation != nil)
}

func (b editBatchPlanner) publishAcceptance(ctx context.Context, item *editAcceptance) *DocumentEditResult {
	s := b.s
	d := item.document
	result := &DocumentEditResult{Document: s.withParticipants(ctx, d), Saved: !d.Dirty && !d.Diverged, HeldVersionID: d.HeldAgentVersionID}
	if item.mutation == nil {
		return result
	}
	saved, err := s.finishMutation(ctx, item.project, d, item.mutation)
	if err == nil {
		result.Document, result.Saved = saved, true
		return result
	}
	current, getErr := s.store.Get(ctx, d.ID)
	if getErr != nil {
		result.PublicationError = errors.Join(err, getErr)
		return result
	}
	if projectionErr := s.replicaProjection(ctx, current, nil); projectionErr != nil {
		result.PublicationError = errors.Join(err, projectionErr)
		return result
	}
	result.Document, result.HeldVersionID = s.withParticipants(ctx, current), current.HeldAgentVersionID
	if !errors.Is(err, projectsource.ErrSourceWriteConflict) || result.HeldVersionID == "" {
		result.PublicationError = err
	}
	return result
}

// EditAccepted reports whether an edit already changed the document's text.
func (b editBatchPlanner) EditAccepted(ctx context.Context, documentID, operationID string) (bool, error) {
	var accepted bool
	err := b.s.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_text_contributions WHERE document_id=? AND operation_id=?)`, documentID, operationID).Scan(&accepted)
	return accepted, err
}
