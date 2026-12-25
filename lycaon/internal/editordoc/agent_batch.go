package editordoc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/pkg/api"
)

const maxAgentBatchDocuments = 256

type agentAcceptance struct {
	input    AgentEdit
	document *Document
	project  *project.Project
	plan     *agentPlan
	previous int64
	mutation *Mutation
	held     sourceledger.PreparedHeldEdit
}

// ApplyAgentEdits validates all anchors before accepting any agent text. The
// accepted document heads and publication intents share one writer transaction.
// Results retain input order; publication failures belong to individual files.
func (a *AgentService) ApplyAgentEdits(ctx context.Context, inputs []AgentEdit) ([]*AgentEditResult, error) {
	if len(inputs) == 0 {
		return []*AgentEditResult{}, nil
	}
	return whenFree(ctx, a.s, func() ([]*AgentEditResult, error) { return a.applyAgentEdits(ctx, inputs) })
}

func (a *AgentService) applyAgentEdits(ctx context.Context, inputs []AgentEdit) ([]*AgentEditResult, error) {
	s := a.s
	keys, err := agentBatchKeys(inputs)
	if err != nil {
		return nil, err
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.lockDocuments(keys)
	defer unlock()
	batch, err := s.openAgentBatch(ctx, inputs)
	if err != nil {
		return nil, err
	}
	replays, err := s.agentBatchAccepted(ctx, batch)
	if err != nil {
		return nil, err
	}
	if replays {
		return s.replayAgentBatch(ctx, batch)
	}
	release, err := s.holdAgentBatch(ctx, batch)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.planAgentBatch(ctx, batch); err != nil {
		return nil, err
	}
	defer func() {
		for _, item := range batch {
			if item.held != nil {
				item.held.Close()
			}
		}
	}()
	for _, item := range batch {
		if err := s.prepareAgentAcceptance(ctx, item); err != nil {
			s.recoverHistoryCapacity(ctx, item.document.ID, err)
			return nil, err
		}
	}
	if err := s.store.Tx(ctx, func(tx *sql.Tx) error {
		for _, item := range batch {
			if err := s.commitAgentAcceptance(ctx, tx, item); err != nil {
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
	results := make([]*AgentEditResult, len(batch))
	for i, item := range batch {
		results[i] = s.publishAgentAcceptance(ctx, item)
	}
	a.observeAcceptedAgentEditsWEA(batch, results)
	return results, nil
}

func agentBatchKeys(inputs []AgentEdit) ([]string, error) {
	if len(inputs) > maxAgentBatchDocuments {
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

func (b agentBatchPlanner) openAgentBatch(ctx context.Context, inputs []AgentEdit) ([]*agentAcceptance, error) {
	s := b.s
	batch := make([]*agentAcceptance, len(inputs))
	for i, in := range inputs {
		d, err := s.checked(ctx, in.DocumentID, in.ProjectID)
		if err != nil {
			return nil, err
		}
		p, err := s.projectBranch(ctx, d.ProjectID, d.BranchID)
		if err != nil {
			return nil, err
		}
		batch[i] = &agentAcceptance{input: in, document: d, project: p}
	}
	return batch, nil
}

// agentBatchAccepted reports a batch whose edits were all accepted before.
func (b agentBatchPlanner) agentBatchAccepted(ctx context.Context, batch []*agentAcceptance) (bool, error) {
	replays := 0
	for _, item := range batch {
		var digest string
		err := b.s.store.db.QueryRowContext(ctx, `SELECT input_digest FROM editor_agent_receipts WHERE document_id=? AND operation_id=?`, item.document.ID, item.input.OperationID).Scan(&digest)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		inputDigest, err := agentInputDigest(item.input)
		if err != nil {
			return false, err
		}
		if digest != inputDigest {
			return false, ErrOperationConflict
		}
		replays++
	}
	if replays > 0 && replays != len(batch) {
		return false, ErrOperationConflict
	}
	return replays > 0, nil
}

// holdAgentBatch holds every document of the batch, or none. All batches take
// their files in the order of their paths.
func (b agentBatchPlanner) holdAgentBatch(ctx context.Context, batch []*agentAcceptance) (func(), error) {
	ordered := slices.Clone(batch)
	slices.SortFunc(ordered, func(a, b *agentAcceptance) int {
		return cmp.Or(strings.Compare(a.document.RootID, b.document.RootID), strings.Compare(a.document.Path, b.document.Path))
	})
	releases := make([]func(), 0, len(ordered))
	release := func() {
		for _, free := range slices.Backward(releases) {
			free()
		}
	}
	for _, item := range ordered {
		held, err := b.s.holdDocument(ctx, item.project, item.document.ID)
		if err != nil {
			release()
			return nil, err
		}
		item.document = held.Document
		releases = append(releases, held.release)
	}
	return release, nil
}

func (b agentBatchPlanner) planAgentBatch(ctx context.Context, batch []*agentAcceptance) error {
	s := b.s
	for _, item := range batch {
		if err := s.admitExecutionPin(ctx, item.document, item.input); err != nil {
			return err
		}
		if item.input.ReviewedRevision != 0 {
			seen, err := s.textSeenAt(ctx, item.document, item.input.ReviewedRevision)
			if err != nil {
				return err
			}
			if !seen {
				return ErrRevisionConflict
			}
		}
		plan, err := s.planAgentEdit(ctx, item.document, item.input)
		if err != nil {
			return err
		}
		item.plan = plan
	}
	return nil
}

func (b agentBatchPlanner) replayAgentBatch(ctx context.Context, batch []*agentAcceptance) ([]*AgentEditResult, error) {
	s := b.s
	results := make([]*AgentEditResult, len(batch))
	for i, item := range batch {
		result, err := s.replayAgentEdit(ctx, item.document, item.input)
		if err != nil {
			return nil, err
		}
		results[i] = result
	}
	return results, nil
}

func (b agentBatchPlanner) prepareAgentAcceptance(ctx context.Context, item *agentAcceptance) error {
	s := b.s
	d := item.document
	item.previous = d.Revision
	d.Draft, d.plannedEdits = item.plan.content, item.plan.edits
	d.Dirty = d.Draft != d.BaseContent || d.EOL != d.BaseEOL || d.MixedEOL != d.BaseMixedEOL
	d.Revision++
	d.UpdatedAt = time.Now().UTC()
	d.authorship = authorshipContext{sessionID: item.input.SessionID, turn: item.input.Turn, toolCallID: item.input.ToolCallID, toolName: item.input.ToolName}
	if err := s.prepareTextTransition(ctx, d, item.previous, textActor{kind: actorAgent}, item.input.OperationID); err != nil {
		return err
	}
	if d.Dirty && d.Diverged {
		var err error
		item.held, err = s.prepareRetainedAgentEdit(ctx, d, item.input)
		if err != nil {
			return err
		}
	}
	if d.Dirty && !d.Diverged {
		in := item.input
		mutation, err := s.prepareSaveMutation(ctx, d, in.OperationID, saveActor{Origin: api.SourceChangeOriginAgent,
			SessionID: strings.TrimSpace(in.SessionID), Turn: in.Turn, ToolCallID: strings.TrimSpace(in.ToolCallID), ToolName: strings.TrimSpace(in.ToolName)})
		if err != nil {
			return err
		}
		item.mutation = mutation
	}
	return nil
}

func (b agentBatchPlanner) commitAgentAcceptance(ctx context.Context, tx *sql.Tx, item *agentAcceptance) error {
	s := b.s
	d := item.document
	if d.Dirty && d.Diverged {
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
	return recordAgentReceipt(ctx, tx, d.ID, item.input, d.HeldAgentVersionID, item.mutation != nil)
}

func (b agentBatchPlanner) publishAgentAcceptance(ctx context.Context, item *agentAcceptance) *AgentEditResult {
	s := b.s
	d := item.document
	result := &AgentEditResult{Document: s.withParticipants(ctx, d), Saved: !d.Dirty && !d.Diverged, HeldVersionID: d.HeldAgentVersionID}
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
