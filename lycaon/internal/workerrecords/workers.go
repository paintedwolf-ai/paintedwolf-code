package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Scope modes a worker is created with.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
)

// DefaultResultsAhead is the default bound on unhandled results a worker may
// deliver before automatic continuation stops with results_waiting.
const DefaultResultsAhead int64 = 8

const maxNameLen = 64

// Worker is one stored worker.
type Worker struct {
	ID                string                `json:"id"`
	ProjectID         string                `json:"project_id"`
	SessionID         string                `json:"session_id"`
	Name              string                `json:"name"`
	AgentType         string                `json:"agent_type"`
	ScopeMode         string                `json:"scope_mode"`
	Charter           api.WorkerTaskCharter `json:"charter"`
	Criteria          []string              `json:"criteria,omitempty"`
	ChildSessionID    string                `json:"child_session_id,omitempty"`
	DelegationID      string                `json:"delegation_id,omitempty"`
	LegID             string                `json:"leg_id,omitempty"`
	WorkflowRunID     string                `json:"workflow_run_id,omitempty"`
	WorkflowPhase     string                `json:"workflow_phase,omitempty"`
	WorkflowWorkID    string                `json:"workflow_work_id,omitempty"`
	BlueprintPath     string                `json:"blueprint_path,omitempty"`
	BlueprintRevision string                `json:"blueprint_revision,omitempty"`
	BaseSHA           string                `json:"base_sha,omitempty"`
	Files             []string              `json:"files,omitempty"`
	ClosedAt          string                `json:"closed_at,omitempty"`
	ClosedReason      string                `json:"closed_reason,omitempty"`
	NextRoundOrdinal  int64                 `json:"next_round_ordinal,omitempty"`
	NextMessageSeq    int64                 `json:"next_message_seq,omitempty"`
	ResultsAhead      int64                 `json:"results_ahead"`
	StopRequestedAt   string                `json:"stop_requested_at,omitempty"`
	StopRequestedSeq  int64                 `json:"stop_requested_seq,omitempty"`
	StopReason        string                `json:"stop_reason,omitempty"`
	// TextCopied means the assignment holds text that its coordinator copied.
	TextCopied bool   `json:"text_copied,omitempty"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at,omitempty"`
}

func workerFromRow(w db.Workers) Worker {
	return Worker{
		ID: w.ID, ProjectID: w.ProjectID, SessionID: w.SessionID, Name: w.Name, AgentType: w.AgentType,
		ScopeMode: w.ScopeMode, Charter: decodeCharter(w.CharterJson), ChildSessionID: w.ChildSessionID.String,
		DelegationID: w.DelegationID.String, LegID: w.LegID.String, WorkflowRunID: w.WorkflowRunID.String,
		WorkflowPhase: w.WorkflowPhase, WorkflowWorkID: w.WorkflowWorkID,
		BlueprintPath: w.BlueprintPath, BlueprintRevision: w.BlueprintRevision, BaseSHA: w.BaseSha,
		Files: decodeStringSlice(w.FilesJson), Criteria: decodeStringSlice(w.CriteriaJson),
		ClosedAt: w.ClosedAt.String, ClosedReason: w.ClosedReason,
		NextRoundOrdinal: w.NextRoundOrdinal, NextMessageSeq: w.NextMessageSeq,
		ResultsAhead: w.ResultsAhead, StopRequestedAt: w.StopRequestedAt.String, StopRequestedSeq: w.StopRequestedSeq.Int64, StopReason: w.StopReason,
		TextCopied: w.TextCopied != 0,
		CreatedAt:  w.CreatedAt, UpdatedAt: w.UpdatedAt,
	}
}

// WorkerSpec describes a new worker. An empty Name derives one from the agent
// and a per-session counter.
type WorkerSpec struct {
	// WorkerID is the ID its caller already gave the worker. Empty mints one.
	WorkerID          string                `json:"worker_id,omitempty"`
	Name              string                `json:"name,omitempty"`
	AgentType         string                `json:"agent_type"`
	ScopeMode         string                `json:"scope_mode"`
	Charter           api.WorkerTaskCharter `json:"charter"`
	Criteria          []string              `json:"criteria,omitempty"`
	ChildSessionID    string                `json:"child_session_id,omitempty"`
	DelegationID      string                `json:"delegation_id,omitempty"`
	LegID             string                `json:"leg_id,omitempty"`
	WorkflowRunID     string                `json:"workflow_run_id,omitempty"`
	WorkflowPhase     string                `json:"workflow_phase,omitempty"`
	WorkflowWorkID    string                `json:"workflow_work_id,omitempty"`
	BlueprintPath     string                `json:"blueprint_path,omitempty"`
	BlueprintRevision string                `json:"blueprint_revision,omitempty"`
	BaseSHA           string                `json:"base_sha,omitempty"`
	Files             []string              `json:"files,omitempty"`
	// ResultsAhead sets how many unhandled results the worker may deliver
	// before automatic continuation stops; nil defaults to DefaultResultsAhead.
	ResultsAhead *int64 `json:"results_ahead,omitempty"`
}

// WorkerReceipt names the worker an operation created.
type WorkerReceipt struct {
	WorkerID string `json:"worker_id"`
	Name     string `json:"name"`
}

// CreateWorker records a worker in the actor's session.
func (s *Store) CreateWorker(ctx context.Context, actor Actor, op Op, spec WorkerSpec) (WorkerReceipt, error) {
	spec = normalizeSpec(spec)
	if err := validateSpec(spec); err != nil {
		return WorkerReceipt{}, err
	}
	return run(ctx, s, actor, op, "create_worker", spec, func(q *db.Queries, _ *sql.Tx) (WorkerReceipt, error) {
		session, err := q.GetWorkerSessionBinding(ctx, actor.SessionID)
		if db.IsNoRows(err) {
			return WorkerReceipt{}, ErrInvalidActor
		}
		if err != nil {
			return WorkerReceipt{}, err
		}
		if err := checkCreateBindings(ctx, q, actor.SessionID, spec); err != nil {
			return WorkerReceipt{}, err
		}
		name := spec.Name
		if name == "" {
			if name, err = derivedName(ctx, q, actor.SessionID, spec.AgentType); err != nil {
				return WorkerReceipt{}, err
			}
		} else if _, err := q.GetWorkerByName(ctx, db.GetWorkerByNameParams{SessionID: actor.SessionID, Name: name}); err == nil {
			return WorkerReceipt{}, ErrNameTaken
		} else if !db.IsNoRows(err) {
			return WorkerReceipt{}, err
		}
		id := spec.WorkerID
		if id == "" {
			id = uuid.Must(uuid.NewV7()).String()
		}
		now := s.stamp()
		var runID sql.NullString
		if spec.WorkflowRunID != "" {
			runID = nullString(spec.WorkflowRunID)
		}
		charter, err := encodeCharter(spec.Charter)
		if err != nil {
			return WorkerReceipt{}, err
		}
		resultsAhead := DefaultResultsAhead
		if spec.ResultsAhead != nil {
			resultsAhead = *spec.ResultsAhead
		}
		if err := q.InsertWorker(ctx, db.InsertWorkerParams{
			ID: id, ProjectID: session.ProjectID, SessionID: actor.SessionID, Name: name,
			AgentType: spec.AgentType, ScopeMode: spec.ScopeMode, CharterJson: charter,
			ChildSessionID: nullString(spec.ChildSessionID), DelegationID: nullString(spec.DelegationID),
			LegID: nullString(spec.LegID), WorkflowRunID: runID, WorkflowPhase: spec.WorkflowPhase,
			WorkflowWorkID: spec.WorkflowWorkID, BlueprintPath: spec.BlueprintPath,
			BlueprintRevision: spec.BlueprintRevision, BaseSha: spec.BaseSHA,
			FilesJson: encodeStringSlice(spec.Files), CriteriaJson: encodeStringSlice(spec.Criteria),
			ResultsAhead: resultsAhead, OperationID: op.ID, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return WorkerReceipt{}, err
		}
		return WorkerReceipt{WorkerID: id, Name: name}, nil
	})
}

func normalizeSpec(spec WorkerSpec) WorkerSpec {
	spec.Name = strings.TrimSpace(spec.Name)
	spec.AgentType = strings.TrimSpace(spec.AgentType)
	spec.ScopeMode = strings.TrimSpace(spec.ScopeMode)
	spec.ChildSessionID = strings.TrimSpace(spec.ChildSessionID)
	spec.DelegationID = strings.TrimSpace(spec.DelegationID)
	spec.LegID = strings.TrimSpace(spec.LegID)
	spec.WorkflowRunID = strings.TrimSpace(spec.WorkflowRunID)
	spec.WorkflowPhase = strings.TrimSpace(spec.WorkflowPhase)
	spec.WorkflowWorkID = strings.TrimSpace(spec.WorkflowWorkID)
	spec.BlueprintPath = strings.TrimSpace(spec.BlueprintPath)
	spec.BlueprintRevision = strings.TrimSpace(spec.BlueprintRevision)
	spec.BaseSHA = strings.TrimSpace(spec.BaseSHA)
	spec.Charter = normalizeCharter(spec.Charter)
	spec.Criteria = trimStringSlice(spec.Criteria)
	spec.Files = trimStringSlice(spec.Files)
	return spec
}

func validateSpec(spec WorkerSpec) error {
	switch {
	case utf8.RuneCountInString(spec.Name) > maxNameLen:
		return ErrInvalidName
	case spec.AgentType == "":
		return ErrInvalidAgent
	case spec.ScopeMode != ScopeRead && spec.ScopeMode != ScopeWrite:
		return ErrInvalidScope
	case spec.ResultsAhead != nil && *spec.ResultsAhead < 0:
		return ErrInvalidResultsAhead
	case spec.LegID != "" && spec.DelegationID == "":
		return ErrBindingInvalid
	case spec.WorkflowRunID == "" && spec.WorkflowPhase != "":
		return ErrBindingInvalid
	}
	return nil
}

// checkCreateBindings confirms the child session and workflow run belong to
// the actor's session and that the workflow or blueprint work is not bound to
// another open worker already.
func checkCreateBindings(ctx context.Context, q *db.Queries, sessionID string, spec WorkerSpec) error {
	if spec.ChildSessionID != "" {
		if err := checkChildSession(ctx, q, sessionID, spec.ChildSessionID); err != nil {
			return err
		}
	}
	if spec.WorkflowRunID != "" {
		owner, err := q.GetWorkflowRunSessionID(ctx, spec.WorkflowRunID)
		if db.IsNoRows(err) || (err == nil && owner != sessionID) {
			return ErrBindingInvalid
		}
		if err != nil {
			return err
		}
	}
	if spec.WorkflowWorkID == "" {
		return nil
	}
	workers, err := q.ListSessionWorkers(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.ClosedAt.Valid {
			continue
		}
		if spec.WorkflowRunID != "" && w.WorkflowRunID.String == spec.WorkflowRunID && w.WorkflowPhase == spec.WorkflowPhase && w.WorkflowWorkID == spec.WorkflowWorkID {
			return ErrBindingTaken
		}
		if spec.BlueprintPath != "" && w.BlueprintPath == spec.BlueprintPath && w.WorkflowWorkID == spec.WorkflowWorkID {
			return ErrBindingTaken
		}
	}
	return nil
}

func checkChildSession(ctx context.Context, q *db.Queries, sessionID, childSessionID string) error {
	child, err := q.GetWorkerSessionBinding(ctx, childSessionID)
	if db.IsNoRows(err) || (err == nil && child.ParentSessionID != sessionID) {
		return ErrBindingInvalid
	}
	return err
}

// derivedName is the agent followed by the first free counter in the session.
func derivedName(ctx context.Context, q *db.Queries, sessionID, agent string) (string, error) {
	count, err := q.CountSessionWorkersByAgent(ctx, db.CountSessionWorkersByAgentParams{SessionID: sessionID, AgentType: agent})
	if err != nil {
		return "", err
	}
	for n := count + 1; ; n++ {
		suffix := "-" + strconv.FormatInt(n, 10)
		base := []rune(agent)
		if keep := maxNameLen - len(suffix); len(base) > keep {
			base = base[:keep]
		}
		name := strings.TrimSpace(string(base)) + suffix
		_, err := q.GetWorkerByName(ctx, db.GetWorkerByNameParams{SessionID: sessionID, Name: name})
		if db.IsNoRows(err) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
	}
}

// Worker returns a worker the actor may see.
func (s *Store) Worker(ctx context.Context, actor Actor, workerID string) (Worker, error) {
	if err := actor.check(); err != nil {
		return Worker{}, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return Worker{}, err
	}
	return workerFromRow(w), nil
}

// ResolveHistoryIdentity finds a job, worker record, or child session on the actor's roster.
func (s *Store) ResolveHistoryIdentity(ctx context.Context, actor Actor, identity string) (Worker, error) {
	if err := actor.check(); err != nil {
		return Worker{}, err
	}
	id, err := s.q.ResolveHistoryWorkerID(ctx, db.ResolveHistoryWorkerIDParams{Identity: identity, SessionID: actor.SessionID})
	if db.IsNoRows(err) {
		return Worker{}, ErrWorkerNotFound
	}
	if err != nil {
		return Worker{}, err
	}
	return s.Worker(ctx, actor, id)
}

// Resolve finds a worker by name in the actor's own session.
func (s *Store) Resolve(ctx context.Context, actor Actor, name string) (Worker, error) {
	if err := actor.check(); err != nil {
		return Worker{}, err
	}
	w, err := s.q.GetWorkerByName(ctx, db.GetWorkerByNameParams{SessionID: actor.SessionID, Name: strings.TrimSpace(name)})
	if db.IsNoRows(err) {
		return Worker{}, ErrWorkerNotFound
	}
	if err != nil {
		return Worker{}, err
	}
	return workerFromRow(w), nil
}

// Workers lists the actor's session's workers in creation order.
func (s *Store) Workers(ctx context.Context, actor Actor) ([]Worker, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	rows, err := s.q.ListSessionWorkers(ctx, actor.SessionID)
	if err != nil {
		return nil, err
	}
	out := make([]Worker, 0, len(rows))
	for _, w := range rows {
		out = append(out, workerFromRow(w))
	}
	return out, nil
}

// CloseReceipt confirms a closed worker.
type CloseReceipt struct {
	WorkerID string `json:"worker_id"`
	ClosedAt string `json:"closed_at"`
}

// Close reasons the host writes itself.
const (
	CloseSuperseded = "superseded"
	CloseWithdrawn  = "withdrawn"
)

// Close ends a worker's use: a withdrawn plan leg, or a worker whose session
// can no longer be used. Its history stays readable. A closed worker is refused,
// so a receipt shows that its operation closed the worker.
func (s *Store) Close(ctx context.Context, actor Actor, op Op, workerID, reason string) (CloseReceipt, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return CloseReceipt{}, ErrReasonRequired
	}
	return run(ctx, s, actor, op, db.WorkerOperationCloseWorker, []string{workerID, reason}, func(q *db.Queries, _ *sql.Tx) (CloseReceipt, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return CloseReceipt{}, err
		}
		if _, err := q.GetUnsettledWorkerRound(ctx, w.ID); err == nil {
			return CloseReceipt{}, ErrRoundUnsettled
		} else if !db.IsNoRows(err) {
			return CloseReceipt{}, err
		}
		now := s.stamp()
		return CloseReceipt{WorkerID: w.ID, ClosedAt: now}, closeWorker(ctx, q, w.ID, actor.PrincipalID, reason, now)
	})
}

// WithdrawPlanned closes a planned worker that is no longer wanted and reports whether
// it did: a worker somebody else closed first is already gone.
func (s *Store) WithdrawPlanned(ctx context.Context, actor Actor, op Op, workerID string) (bool, error) {
	_, err := s.Close(ctx, actor, op, workerID, CloseWithdrawn)
	if errors.Is(err, ErrWorkerClosed) {
		return false, nil
	}
	return err == nil, err
}

func closeWorker(ctx context.Context, q *db.Queries, workerID, closedBy, reason, now string) error {
	if err := q.DeleteRoundlessWorkerProducerDependencies(ctx, workerID); err != nil {
		return err
	}
	if _, err := q.CloseWorker(ctx, db.CloseWorkerParams{ClosedAt: nullString(now), ClosedReason: reason, ID: workerID}); err != nil {
		return err
	}
	_, err := q.EndWorkerReplyRequests(ctx, db.EndWorkerReplyRequestsParams{ClosedBy: closedBy, ClosedAt: nullString(now), WorkerID: workerID})
	return err
}

// SettleWithdrawal closes a worker whose withdrawal its last round has now
// settled for. Any other worker stays open.
func SettleWithdrawal(ctx context.Context, q *db.Queries, w db.Workers, now string) error {
	if w.StopWithdraws == 0 || w.ClosedAt.Valid {
		return nil
	}
	return closeWorker(ctx, q, w.ID, w.SessionID, withdrawalReason(w.StopReason), now)
}

func withdrawalReason(reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return reason
	}
	return CloseWithdrawn
}

// Self returns the worker whose child session the actor runs in.
func (s *Store) Self(ctx context.Context, actor Actor) (Worker, error) {
	if err := actor.check(); err != nil {
		return Worker{}, err
	}
	w, err := s.q.GetWorkerByChildSession(ctx, nullString(actor.SessionID))
	if db.IsNoRows(err) {
		return Worker{}, ErrWorkerNotFound
	}
	if err != nil {
		return Worker{}, err
	}
	return workerFromRow(w), nil
}

// SetCharter replaces a worker's task charter.
func (s *Store) SetCharter(ctx context.Context, actor Actor, op Op, workerID string, charter api.WorkerTaskCharter) (Worker, error) {
	charter = normalizeCharter(charter)
	if charter.Goal == "" {
		return Worker{}, ErrInvalidProfile
	}
	return run(ctx, s, actor, op, "set_charter", []any{workerID, charter}, func(q *db.Queries, _ *sql.Tx) (Worker, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return Worker{}, err
		}
		w.CharterJson, err = encodeCharter(charter)
		if err != nil {
			return Worker{}, err
		}
		if _, err := q.UpdateWorkerProfile(ctx, db.UpdateWorkerProfileParams{AgentType: w.AgentType, ScopeMode: w.ScopeMode, CharterJson: w.CharterJson, UpdatedAt: s.stamp(), ID: w.ID}); err != nil {
			return Worker{}, err
		}
		return workerFromRow(w), nil
	})
}

// ResultsAheadReceipt confirms an updated results_ahead bound on a worker.
type ResultsAheadReceipt struct {
	WorkerID     string `json:"worker_id"`
	Name         string `json:"name"`
	ResultsAhead int64  `json:"results_ahead"`
}

// SetResultsAhead updates a worker's results_ahead bound in any worker state.
// It sends no message, starts and stops no round, accounts for nothing, and
// does not clear a recorded stop request.
func (s *Store) SetResultsAhead(ctx context.Context, actor Actor, op Op, workerID string, resultsAhead int64) (ResultsAheadReceipt, error) {
	if resultsAhead < 0 {
		return ResultsAheadReceipt{}, ErrInvalidResultsAhead
	}
	return run(ctx, s, actor, op, "set_results_ahead", []any{workerID, resultsAhead}, func(q *db.Queries, _ *sql.Tx) (ResultsAheadReceipt, error) {
		w, err := coordinatorWorkerAnyState(ctx, q, actor, workerID)
		if err != nil {
			return ResultsAheadReceipt{}, err
		}
		if _, err := q.SetWorkerResultsAhead(ctx, db.SetWorkerResultsAheadParams{
			ResultsAhead: resultsAhead,
			UpdatedAt:    s.stamp(),
			ID:           w.ID,
		}); err != nil {
			return ResultsAheadReceipt{}, err
		}
		return ResultsAheadReceipt{WorkerID: w.ID, Name: w.Name, ResultsAhead: resultsAhead}, nil
	})
}

// MarkTextCopied records that a worker's assignment holds text that its
// coordinator copied, from saved rows or from text this app did not author.
func (s *Store) MarkTextCopied(ctx context.Context, actor Actor, op Op, workerID string) error {
	_, err := run(ctx, s, actor, op, "mark_text_copied", workerID, func(q *db.Queries, _ *sql.Tx) (string, error) {
		w, err := coordinatorWorkerAnyState(ctx, q, actor, workerID)
		if err != nil {
			return "", err
		}
		_, err = q.SetWorkerTextCopied(ctx, db.SetWorkerTextCopiedParams{UpdatedAt: s.stamp(), ID: w.ID})
		return w.ID, err
	})
	return err
}

// TextCopied reports whether the worker that jobID runs was assigned copied
// text.
func (s *Store) TextCopied(ctx context.Context, jobID string) (bool, error) {
	copied, err := s.q.WorkerTextCopied(ctx, jobID)
	if db.IsNoRows(err) {
		return false, nil
	}
	return copied != 0, err
}

// RequestStop records a stop request and its reason on the worker's row and
// returns the job ID of its unsettled round as read in the same transaction, or
// empty when the worker currently has no unsettled round. A running round reads
// the request before its next step and closes out; a round that no executor
// holds is fenced here, so nothing can claim it afterwards.
func (s *Store) RequestStop(ctx context.Context, actor Actor, workerID, reason string) (string, error) {
	return s.requestStop(ctx, actor, workerID, reason, false)
}

// Withdraw stops a worker that has not run and closes it, at once or together
// with the settlement of its waiting round, whose job it returns.
func (s *Store) Withdraw(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	jobID, err := s.requestStop(ctx, actor, workerID, reason, true)
	if err != nil || jobID != "" {
		return jobID, err
	}
	_, err = s.Close(ctx, actor, op, workerID, withdrawalReason(reason))
	return "", err
}

func (s *Store) requestStop(ctx context.Context, actor Actor, workerID, reason string, withdraw bool) (string, error) {
	if err := actor.check(); err != nil {
		return "", err
	}
	withdraws := int64(0)
	if withdraw {
		withdraws = 1
	}
	var jobID string
	err := s.transact(ctx, func(q *db.Queries, _ *sql.Tx) error {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return err
		}
		now := s.stamp()
		if _, err := q.RecordWorkerStopRequested(ctx, db.RecordWorkerStopRequestedParams{
			RequestedAt: now,
			Reason:      strings.TrimSpace(reason),
			Withdraws:   withdraws,
			ID:          w.ID,
		}); err != nil {
			return err
		}
		round, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		jobID = round.JobID
		_, err = q.FenceIdleWorkerJob(ctx, db.FenceIdleWorkerJobParams{RequestedAt: nullString(now), ID: jobID})
		return err
	})
	if err != nil {
		return "", err
	}
	return jobID, nil
}

// RequestedStop returns the reason of the coordinator's stop that the round in
// childSessionID has yet to close out for.
func (s *Store) RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error) {
	reason, err = s.q.GetRequestedWorkerStop(ctx, nullString(strings.TrimSpace(childSessionID)))
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return reason, err == nil, err
}

// OpenLaneRoots lists the current lane of every open worker, for the host
// paths that keep branch trees on disk.
func (s *Store) OpenLaneRoots(ctx context.Context) ([]string, error) {
	return s.q.ListOpenWorkerLaneRefs(ctx)
}

// ByWorkflowRun lists all workers bound to runID in creation order.
func (s *Store) ByWorkflowRun(ctx context.Context, runID string) ([]Worker, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, nil
	}
	rows, err := s.q.ListWorkflowRunWorkers(ctx, nullString(runID))
	if err != nil {
		return nil, err
	}
	out := make([]Worker, 0, len(rows))
	for _, w := range rows {
		out = append(out, workerFromRow(w))
	}
	return out, nil
}

// ByBlueprint lists all workers in the actor's session bound to blueprintPath.
func (s *Store) ByBlueprint(ctx context.Context, actor Actor, blueprintPath string) ([]Worker, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	blueprintPath = strings.TrimSpace(blueprintPath)
	if blueprintPath == "" {
		return nil, nil
	}
	rows, err := s.q.ListSessionBlueprintWorkers(ctx, db.ListSessionBlueprintWorkersParams{
		SessionID: actor.SessionID, BlueprintPath: blueprintPath,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Worker, 0, len(rows))
	for _, w := range rows {
		out = append(out, workerFromRow(w))
	}
	return out, nil
}

// UpdatePlanned reconciles an unstarted planned worker's specification and
// producer prerequisites. Workers that have already started a round are refused.
func (s *Store) UpdatePlanned(ctx context.Context, actor Actor, op Op, workerID string, spec WorkerSpec, afterWorkers []string) (Worker, error) {
	spec = normalizeSpec(spec)
	if err := validateSpec(spec); err != nil {
		return Worker{}, err
	}
	afterWorkers = normalizeWorkerNames(afterWorkers)
	return run(ctx, s, actor, op, "update_planned_worker", []any{workerID, spec, afterWorkers}, func(q *db.Queries, _ *sql.Tx) (Worker, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return Worker{}, err
		}
		if spec.WorkflowRunID != "" {
			owner, oErr := q.GetWorkflowRunSessionID(ctx, spec.WorkflowRunID)
			if db.IsNoRows(oErr) || (oErr == nil && owner != w.SessionID) {
				return Worker{}, ErrBindingInvalid
			}
			if oErr != nil {
				return Worker{}, oErr
			}
		}
		now := s.stamp()
		var runID sql.NullString
		if spec.WorkflowRunID != "" {
			runID = nullString(spec.WorkflowRunID)
		}
		charter, err := encodeCharter(spec.Charter)
		if err != nil {
			return Worker{}, err
		}
		n, err := q.UpdatePlannedWorker(ctx, db.UpdatePlannedWorkerParams{
			AgentType: spec.AgentType, ScopeMode: spec.ScopeMode, CharterJson: charter,
			WorkflowRunID: runID, WorkflowPhase: spec.WorkflowPhase,
			BlueprintRevision: spec.BlueprintRevision, BaseSha: spec.BaseSHA,
			FilesJson: encodeStringSlice(spec.Files), CriteriaJson: encodeStringSlice(spec.Criteria),
			UpdatedAt: now, ID: w.ID,
		})
		if err != nil {
			return Worker{}, err
		}
		if n == 0 {
			return Worker{}, ErrRoundUnsettled
		}
		if err := q.DeleteRoundlessWorkerProducerDependencies(ctx, w.ID); err != nil {
			return Worker{}, err
		}
		for _, name := range afterWorkers {
			producer, pErr := q.GetWorkerByName(ctx, db.GetWorkerByNameParams{SessionID: w.SessionID, Name: name})
			if db.IsNoRows(pErr) {
				return Worker{}, ErrPrerequisiteUnknown
			}
			if pErr != nil {
				return Worker{}, pErr
			}
			if producer.ID == w.ID {
				return Worker{}, ErrPrerequisiteSelf
			}
			if cErr := checkNoCycle(ctx, q, w.ID, producer.ID); cErr != nil {
				return Worker{}, cErr
			}
			if iErr := q.InsertWorkerDependency(ctx, db.InsertWorkerDependencyParams{
				WorkerID: w.ID, ProducerWorkerID: nullString(producer.ID), OperationID: op.ID, CreatedAt: now,
			}); iErr != nil && !db.IsUniqueConstraint(iErr) {
				return Worker{}, iErr
			}
		}
		updated, err := q.GetWorker(ctx, w.ID)
		if err != nil {
			return Worker{}, err
		}
		return workerFromRow(updated), nil
	})
}

func trimStringSlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeStringSlice(items []string) string {
	clean := trimStringSlice(items)
	if len(clean) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func decodeStringSlice(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || len(out) == 0 {
		return nil
	}
	return out
}

func normalizeCharter(charter api.WorkerTaskCharter) api.WorkerTaskCharter {
	charter.Goal = strings.TrimSpace(charter.Goal)
	charter.KnownFacts = trimStringSlice(charter.KnownFacts)
	charter.Constraints = trimStringSlice(charter.Constraints)
	charter.DoneWhen = trimStringSlice(charter.DoneWhen)
	charter.ContextRefs = trimStringSlice(charter.ContextRefs)
	charter.SharedContext = strings.TrimSpace(charter.SharedContext)
	if charter.Supplement != nil {
		supp := normalizeCharter(*charter.Supplement)
		supp.Supplement = nil
		charter.Supplement = &supp
	}
	return charter
}

func encodeCharter(charter api.WorkerTaskCharter) (string, error) {
	raw, err := json.Marshal(normalizeCharter(charter))
	return string(raw), err
}

func decodeCharter(raw string) api.WorkerTaskCharter {
	var charter api.WorkerTaskCharter
	_ = json.Unmarshal([]byte(raw), &charter)
	return normalizeCharter(charter)
}
