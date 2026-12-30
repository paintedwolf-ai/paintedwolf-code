package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// knownExecutionTarget reports whether target is a declared execution target.
func knownExecutionTarget(target string) bool {
	return slices.Contains(api.AllExecutionTargetValues(), api.ExecutionTarget(target))
}

// Round is one stored round.
type Round struct {
	WorkerID            string `json:"worker_id"`
	Ordinal             int64  `json:"ordinal"`
	JobID               string `json:"job_id"`
	InstructionFirstSeq int64  `json:"instruction_first_seq,omitempty"`
	InstructionLastSeq  int64  `json:"instruction_last_seq,omitempty"`
	ExecutionTarget     string `json:"execution_target"`
	ReviewSubject       string `json:"review_subject,omitempty"`
	CreatedAt           string `json:"created_at"`
	SettledAt           string `json:"settled_at,omitempty"`
	// CheckpointID is what the round published; a result handle resolves to it.
	CheckpointID string `json:"checkpoint_id,omitempty"`
	changed      sql.NullBool
	// FileResult includes earlier work waiting for a decision even when its history is unknown.
	FileResult          bool `json:"-"`
	legacyFolderHolders sql.NullInt64
	startCheckpointID   sql.NullString
	// ResultID is the round's immutable result once its job settled.
	ResultID string `json:"result_id,omitempty"`
	// Brief is the worker's standing brief when the round was admitted, after
	// any change the admission made; empty when none was recorded.
	Brief string `json:"brief,omitempty"`
}

// CheckBranchRelease blocks removal while a round is unsettled or the
// migration could not attribute a shared folder to its single holder.
func CheckBranchRelease(ctx context.Context, q *db.Queries, jobID string) error {
	row, err := q.GetWorkerRoundByJob(ctx, jobID)
	if db.IsNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return roundFromRow(row).checkFolderHolders()
}

func (r Round) checkFolderHolders() error {
	if _, _, err := r.Subject(); err != nil {
		return err
	}
	if r.SettledAt == "" {
		return fmt.Errorf("worker round %s has not settled", r.JobID)
	}
	if r.legacyFolderHolders.Valid && r.legacyFolderHolders.Int64 != 1 {
		return fmt.Errorf("worker round %s has no exclusive claim to the earlier folder checkpoint", r.JobID)
	}
	return nil
}

// LiveStart returns an empty ID only when the prepared base is known.
func (r Round) LiveStart() (string, error) {
	if r.SettledAt != "" || !r.startCheckpointID.Valid {
		return "", fmt.Errorf("worker round %s has no live starting point", r.JobID)
	}
	return r.startCheckpointID.String, nil
}

// PublishedCheckpoint selects the round's own result. A migrated round
// can use the folder record only if no other job shared it at upgrade.
func (r Round) PublishedCheckpoint(folderID string) (string, error) {
	if err := r.checkFolderHolders(); err != nil {
		return "", err
	}
	if id := r.SealedCheckpoint(); id != "" {
		return id, nil
	}
	if r.legacyFolderHolders.Valid {
		return folderID, nil
	}
	return "", fmt.Errorf("worker round %s settled without a checkpoint", r.JobID)
}

func roundFromRow(r db.WorkerRounds) Round {
	return Round{
		WorkerID: r.WorkerID, Ordinal: r.Ordinal, JobID: r.JobID,
		InstructionFirstSeq: r.InstructionFirstSeq.Int64, InstructionLastSeq: r.InstructionLastSeq.Int64,
		ExecutionTarget: r.ExecutionTarget, ReviewSubject: r.ReviewSubjectJson,
		CreatedAt: r.CreatedAt, SettledAt: r.SettledAt.String, CheckpointID: r.CheckpointID.String, legacyFolderHolders: r.LegacyFolderHolders, startCheckpointID: r.StartCheckpointID, Brief: r.Brief,
	}
}

// Changed reports what was recorded, independently of a pending decision.
func (r Round) Changed() *bool {
	if !r.changed.Valid {
		return nil
	}
	return &r.changed.Bool
}

// SealedCheckpoint identifies an immutable publication for review or stacking.
// A folder retained from an earlier version does not establish one.
func (r Round) SealedCheckpoint() string { return r.CheckpointID }

// ErrSourceUnavailable means a round cannot supply a fixed copy for another worker.
var ErrSourceUnavailable = errors.New("worker result has no sealed source")

// ResultSource is a known starting point for another worker.
type ResultSource struct {
	CheckpointID string
}

// Changed distinguishes a sealed change from the unchanged base.
func (s ResultSource) Changed() bool { return s.CheckpointID != "" }

// ResultBase returns the sealed source for a reviewer or stacked worker.
// Only a recorded negative allows a stacked worker to use the prepared base.
func (r Round) ResultBase() (ResultSource, error) {
	if id := r.SealedCheckpoint(); id != "" {
		return ResultSource{CheckpointID: id}, nil
	}
	if changed := r.Changed(); changed != nil && !*changed {
		return ResultSource{}, nil
	}
	return ResultSource{}, ErrSourceUnavailable
}

func resultRound(r db.ListWorkerRoundsRow) Round {
	round := roundFromRow(db.WorkerRounds{
		WorkerID: r.WorkerID, Ordinal: r.Ordinal, JobID: r.JobID, InstructionFirstSeq: r.InstructionFirstSeq,
		InstructionLastSeq: r.InstructionLastSeq, ExecutionTarget: r.ExecutionTarget, ReviewSubjectJson: r.ReviewSubjectJson,
		OperationID: r.OperationID, CreatedAt: r.CreatedAt, SettledAt: r.SettledAt, CheckpointID: r.CheckpointID, LegacyFolderHolders: r.LegacyFolderHolders, StartCheckpointID: r.StartCheckpointID, Brief: r.Brief,
	})
	round.ResultID, round.changed, round.FileResult = r.ResultID, r.Changed, r.FileResult
	return round
}

// RoundSpec admits a round on a job. The instruction range names the
// coordinator messages the round starts with.
type RoundSpec struct {
	JobID               string          `json:"job_id"`
	InstructionFirstSeq int64           `json:"instruction_first_seq,omitempty"`
	InstructionLastSeq  int64           `json:"instruction_last_seq,omitempty"`
	ExecutionTarget     string          `json:"execution_target"`
	ReviewSubject       json.RawMessage `json:"review_subject,omitempty"`
	BaseResultID        string          `json:"base_result_id,omitempty"`
}

// RoundReceipt names an admitted round.
type RoundReceipt struct {
	WorkerID string `json:"worker_id"`
	Ordinal  int64  `json:"ordinal"`
	JobID    string `json:"job_id"`
}

// AdmitRound records a new round. A worker has at most one unsettled round,
// and its job must belong to the worker's sessions.
func (s *Store) AdmitRound(ctx context.Context, actor Actor, op Op, workerID string, spec RoundSpec) (RoundReceipt, error) {
	spec.JobID = strings.TrimSpace(spec.JobID)
	spec.BaseResultID = strings.TrimSpace(spec.BaseResultID)
	if _, _, err := validateRoundSpec(spec); err != nil {
		return RoundReceipt{}, err
	}
	return run(ctx, s, actor, op, "admit_round", []any{workerID, spec}, func(q *db.Queries, _ *sql.Tx) (RoundReceipt, error) {
		return admitRoundRow(ctx, q, s.stamp(), actor, op, workerID, spec)
	})
}

func validateRoundSpec(spec RoundSpec) (ReviewSubject, bool, error) {
	subject, review, err := DecodeReviewSubject(spec.JobID, string(spec.ReviewSubject))
	if err != nil {
		return ReviewSubject{}, false, fmt.Errorf("%w: %w", ErrInvalidRound, err)
	}
	if spec.JobID == "" || !knownExecutionTarget(spec.ExecutionTarget) ||
		(spec.InstructionFirstSeq == 0) != (spec.InstructionLastSeq == 0) || spec.InstructionLastSeq < spec.InstructionFirstSeq {
		return ReviewSubject{}, false, ErrInvalidRound
	}
	return subject, review, nil
}

func admitRoundRow(ctx context.Context, q *db.Queries, now string, actor Actor, op Op, workerID string, spec RoundSpec) (RoundReceipt, error) {
	w, err := coordinatorWorker(ctx, q, actor, workerID)
	if err != nil {
		return RoundReceipt{}, err
	}
	if _, err := q.GetUnsettledWorkerRound(ctx, w.ID); err == nil {
		return RoundReceipt{}, ErrRoundUnsettled
	} else if !db.IsNoRows(err) {
		return RoundReceipt{}, err
	}
	job, err := q.GetWorkerJobBinding(ctx, spec.JobID)
	if db.IsNoRows(err) {
		return RoundReceipt{}, ErrJobBinding
	}
	if err != nil {
		return RoundReceipt{}, err
	}
	if job.ParentSessionID != w.SessionID || (job.ChildSessionID != "" && w.ChildSessionID.Valid && job.ChildSessionID != w.ChildSessionID.String) {
		return RoundReceipt{}, ErrJobBinding
	}
	if err := runstate.RequireOpenRun(ctx, q, job.WorkflowRunID); err != nil {
		return RoundReceipt{}, err
	}
	if _, err := q.GetWorkerRoundByJob(ctx, spec.JobID); err == nil {
		return RoundReceipt{}, ErrJobBinding
	} else if !db.IsNoRows(err) {
		return RoundReceipt{}, err
	}
	if spec.InstructionLastSeq >= w.NextMessageSeq {
		return RoundReceipt{}, ErrInvalidRound
	}
	ordinal, err := q.AllocateWorkerRoundOrdinal(ctx, db.AllocateWorkerRoundOrdinalParams{UpdatedAt: now, ID: w.ID})
	if err != nil {
		return RoundReceipt{}, err
	}
	if err := q.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
		WorkerID: w.ID, Ordinal: ordinal, JobID: spec.JobID,
		InstructionFirstSeq: nullInt(spec.InstructionFirstSeq), InstructionLastSeq: nullInt(spec.InstructionLastSeq),
		ExecutionTarget: spec.ExecutionTarget, ReviewSubjectJson: string(spec.ReviewSubject),
		OperationID: op.ID, CreatedAt: now, Brief: decodeCharter(w.CharterJson).Goal,
	}); err != nil {
		return RoundReceipt{}, err
	}
	if spec.BaseResultID != "" {
		existingDeps, depErr := q.ListWorkerDependencies(ctx, w.ID)
		if depErr != nil {
			return RoundReceipt{}, depErr
		}
		var existingBase string
		for _, d := range existingDeps {
			if d.BaseResultID.Valid && strings.TrimSpace(d.BaseResultID.String) != "" {
				existingBase = strings.TrimSpace(d.BaseResultID.String)
				break
			}
		}
		switch {
		case existingBase == "":
			if err := q.InsertWorkerDependency(ctx, db.InsertWorkerDependencyParams{
				WorkerID: w.ID, BaseResultID: nullString(spec.BaseResultID), OperationID: op.ID, CreatedAt: now,
			}); err != nil {
				return RoundReceipt{}, err
			}
		case existingBase != spec.BaseResultID:
			return RoundReceipt{}, ErrBaseResultMismatch
		}
	}
	return RoundReceipt{WorkerID: w.ID, Ordinal: ordinal, JobID: spec.JobID}, nil
}

// StartWorkerRequest describes one atomic worker+job+round start.
// RoundStart is set for instruct_worker (which records an instruction message,
// optional profile update, and optional result accounting); otherwise RoundSpec
// admits the round.
type StartWorkerRequest struct {
	Actor            Actor
	WorkerOp         Op
	RoundOp          Op
	ReviewOp         Op
	BriefOp          Op
	ExistingWorkerID string
	Charter          *api.WorkerTaskCharter
	WorkerSpec       WorkerSpec
	RoundSpec        RoundSpec
	RoundStart       *RoundStart
	BeforeCreate     func(ctx context.Context, tx *StartWorkerTx) error
	InsertJob        func(ctx context.Context, tx *sql.Tx) error
	AnnounceJob      func(ctx context.Context, tx *sql.Tx) error
}

// StartWorkerResult names the worker and round started by StartWorkerRound.
type StartWorkerResult struct {
	Worker     WorkerReceipt
	Round      RoundReceipt
	RoundStart *RoundStartReceipt
}

// StartWorkerRound atomically supersedes any earlier worker (via BeforeCreate)
// or updates a planned worker's charter (via Charter), creates a new worker
// when ExistingWorkerID is empty, inserts its job row via InsertJob, admits or
// starts the worker's round, and—for a review or follow-up instruction—accounts
// for the prior result in a single SQLite transaction so a refused or
// broken-off start leaves either the exact state before or the exact state
// after.
func (s *Store) StartWorkerRound(ctx context.Context, req StartWorkerRequest) (StartWorkerResult, error) {
	if req.InsertJob == nil {
		return StartWorkerResult{}, ErrJobBinding
	}
	if req.RoundStart != nil {
		return s.startWorkerRoundWithInstruction(ctx, req)
	}
	if req.ExistingWorkerID == "" {
		req.WorkerSpec = normalizeSpec(req.WorkerSpec)
		if err := validateSpec(req.WorkerSpec); err != nil {
			return StartWorkerResult{}, err
		}
	} else if req.Charter != nil {
		norm := normalizeCharter(*req.Charter)
		if norm.Goal == "" {
			return StartWorkerResult{}, ErrInvalidProfile
		}
		req.Charter = &norm
	}
	req.RoundSpec.JobID = strings.TrimSpace(req.RoundSpec.JobID)
	req.RoundSpec.BaseResultID = strings.TrimSpace(req.RoundSpec.BaseResultID)
	reviewSubject, review, err := validateRoundSpec(req.RoundSpec)
	if err != nil {
		return StartWorkerResult{}, err
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return StartWorkerResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	now := s.stamp()

	var workerReceipt WorkerReceipt
	if req.ExistingWorkerID != "" {
		w, err := coordinatorWorker(ctx, q, req.Actor, req.ExistingWorkerID)
		if err != nil {
			return StartWorkerResult{}, err
		}
		if req.Charter != nil && !reflect.DeepEqual(*req.Charter, decodeCharter(w.CharterJson)) {
			if _, err := runInTx(ctx, q, now, req.Actor, req.BriefOp, "set_charter", []any{w.ID, *req.Charter}, tx, func(q *db.Queries, _ *sql.Tx) (Worker, error) {
				return setCharterRow(ctx, q, now, req.Actor, w.ID, *req.Charter)
			}); err != nil {
				return StartWorkerResult{}, err
			}
		}
		workerReceipt = WorkerReceipt{WorkerID: w.ID, Name: w.Name}
	} else {
		if req.BeforeCreate != nil {
			if err := req.BeforeCreate(ctx, &StartWorkerTx{q: q, tx: tx, now: now}); err != nil {
				return StartWorkerResult{}, err
			}
		}
		workerReceipt, err = runInTx(ctx, q, now, req.Actor, req.WorkerOp, "create_worker", req.WorkerSpec, tx, func(q *db.Queries, _ *sql.Tx) (WorkerReceipt, error) {
			return createWorkerRow(ctx, q, now, req.Actor, req.WorkerOp, req.WorkerSpec)
		})
		if err != nil {
			return StartWorkerResult{}, err
		}
	}
	roundReceipt, err := runInTx(ctx, q, now, req.Actor, req.RoundOp, "admit_round", []any{workerReceipt.WorkerID, req.RoundSpec}, tx, func(q *db.Queries, tx *sql.Tx) (RoundReceipt, error) {
		if err := req.InsertJob(ctx, tx); err != nil {
			return RoundReceipt{}, err
		}
		rec, err := admitRoundRow(ctx, q, now, req.Actor, req.RoundOp, workerReceipt.WorkerID, req.RoundSpec)
		if err != nil {
			return RoundReceipt{}, err
		}
		if req.AnnounceJob != nil {
			if err := req.AnnounceJob(ctx, tx); err != nil {
				return RoundReceipt{}, err
			}
		}
		return rec, nil
	})
	if err != nil {
		return StartWorkerResult{}, err
	}
	if review {
		if _, err := accountResultInTx(ctx, q, tx, now, req.Actor, req.ReviewOp, reviewSubject.ResultID); err != nil {
			return StartWorkerResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return StartWorkerResult{}, err
	}
	return StartWorkerResult{Worker: workerReceipt, Round: roundReceipt}, nil
}

func (s *Store) startWorkerRoundWithInstruction(ctx context.Context, req StartWorkerRequest) (StartWorkerResult, error) {
	if req.ExistingWorkerID == "" {
		return StartWorkerResult{}, ErrWorkerNotFound
	}
	start, err := normalizeAndValidateRoundStart(*req.RoundStart)
	if err != nil {
		return StartWorkerResult{}, err
	}
	tx, err := s.handle.BeginTx(ctx, nil)
	if err != nil {
		return StartWorkerResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	now := s.stamp()
	receipt, err := runInTx(ctx, q, now, req.Actor, req.RoundOp, "start_round", []any{req.ExistingWorkerID, start}, tx, func(q *db.Queries, tx *sql.Tx) (RoundStartReceipt, error) {
		w, err := coordinatorWorker(ctx, q, req.Actor, req.ExistingWorkerID)
		if err != nil {
			return RoundStartReceipt{}, err
		}
		if _, err := q.GetUnsettledWorkerRound(ctx, w.ID); err == nil {
			return RoundStartReceipt{}, ErrRoundUnsettled
		} else if !db.IsNoRows(err) {
			return RoundStartReceipt{}, err
		}
		if err := req.InsertJob(ctx, tx); err != nil {
			return RoundStartReceipt{}, err
		}
		rec, err := startRoundRow(ctx, q, tx, now, req.Actor, req.RoundOp, w, start)
		if err != nil {
			return RoundStartReceipt{}, err
		}
		if req.AnnounceJob != nil {
			if err := req.AnnounceJob(ctx, tx); err != nil {
				return RoundStartReceipt{}, err
			}
		}
		return rec, nil
	})
	if err != nil {
		return StartWorkerResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return StartWorkerResult{}, err
	}
	return StartWorkerResult{
		Worker:     WorkerReceipt{WorkerID: receipt.WorkerID, Name: receipt.WorkerName},
		Round:      receipt.RoundReceipt,
		RoundStart: &receipt,
	}, nil
}

// Rounds lists a worker's rounds in order.
func (s *Store) Rounds(ctx context.Context, actor Actor, workerID string) ([]Round, error) {
	return actorRounds(ctx, s.q, actor, workerID)
}

func actorRounds(ctx context.Context, q *db.Queries, actor Actor, workerID string) ([]Round, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, q, actor, workerID)
	if err != nil {
		return nil, err
	}
	return listRounds(ctx, q, w.ID)
}

func listRounds(ctx context.Context, q *db.Queries, workerID string) ([]Round, error) {
	rows, err := q.ListWorkerRounds(ctx, workerID)
	if err != nil {
		return nil, err
	}
	out := make([]Round, 0, len(rows))
	for _, r := range rows {
		round := resultRound(r)
		out = append(out, round)
	}
	return out, nil
}

// RoundStart starts a stopped worker's next round on an enqueued job with the
// instruction that starts it. A non-empty Goal replaces the worker's charter
// with a charter of that goal;
// a non-empty AgentType changes the worker's agent and scope mode, and the
// child session's agent with them, so every reader of either sees the new
// agent from the round's first call.
type RoundStart struct {
	JobID           string          `json:"job_id"`
	ExecutionTarget string          `json:"execution_target"`
	ReviewSubject   json.RawMessage `json:"review_subject,omitempty"`
	Instruction     string          `json:"instruction"`
	Goal            string          `json:"goal,omitempty"`
	AgentType       string          `json:"agent_type,omitempty"`
	ScopeMode       string          `json:"scope_mode,omitempty"`
	AccountResultID string          `json:"account_result_id,omitempty"`
}

// RoundStartReceipt names the round and its starting instruction.
type RoundStartReceipt struct {
	RoundReceipt
	WorkerName        string `json:"worker_name"`
	AgentType         string `json:"agent_type"`
	ChildSessionID    string `json:"child_session_id"`
	InstructionSeq    int64  `json:"instruction_seq"`
	AccountedResultID string `json:"accounted_result_id,omitempty"`
}

func normalizeAndValidateRoundStart(start RoundStart) (RoundStart, error) {
	start.JobID = strings.TrimSpace(start.JobID)
	if _, _, err := DecodeReviewSubject(start.JobID, string(start.ReviewSubject)); err != nil {
		return RoundStart{}, fmt.Errorf("%w: %w", ErrInvalidRound, err)
	}
	start.Instruction = strings.TrimSpace(start.Instruction)
	start.Goal = strings.TrimSpace(start.Goal)
	start.AgentType = strings.TrimSpace(start.AgentType)
	if start.JobID == "" || start.Instruction == "" || !knownExecutionTarget(start.ExecutionTarget) {
		return RoundStart{}, ErrInvalidRound
	}
	if (start.AgentType == "") != (start.ScopeMode == "") || (start.ScopeMode != "" && !api.TaskScopeMode(start.ScopeMode).Valid()) {
		return RoundStart{}, ErrInvalidProfile
	}
	return start, nil
}

// StartRound admits the round, records its starting instruction as the
// round's instruction range, and applies any goal or agent change, in one
// transaction.
func (s *Store) StartRound(ctx context.Context, actor Actor, op Op, workerID string, start RoundStart) (RoundStartReceipt, error) {
	start, err := normalizeAndValidateRoundStart(start)
	if err != nil {
		return RoundStartReceipt{}, err
	}
	return run(ctx, s, actor, op, "start_round", []any{workerID, start}, func(q *db.Queries, tx *sql.Tx) (RoundStartReceipt, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return RoundStartReceipt{}, err
		}
		if _, err := q.GetUnsettledWorkerRound(ctx, w.ID); err == nil {
			return RoundStartReceipt{}, ErrRoundUnsettled
		} else if !db.IsNoRows(err) {
			return RoundStartReceipt{}, err
		}
		return startRoundRow(ctx, q, tx, s.stamp(), actor, op, w, start)
	})
}

func startRoundRow(
	ctx context.Context,
	q *db.Queries,
	tx *sql.Tx,
	now string,
	actor Actor,
	op Op,
	w db.Workers,
	start RoundStart,
) (RoundStartReceipt, error) {
	job, err := q.GetWorkerJobBinding(ctx, start.JobID)
	if db.IsNoRows(err) {
		return RoundStartReceipt{}, ErrJobBinding
	}
	if err != nil {
		return RoundStartReceipt{}, err
	}
	if job.ParentSessionID != w.SessionID || !w.ChildSessionID.Valid || (job.ChildSessionID != "" && job.ChildSessionID != w.ChildSessionID.String) {
		return RoundStartReceipt{}, ErrJobBinding
	}
	if err := runstate.RequireOpenRun(ctx, q, job.WorkflowRunID); err != nil {
		return RoundStartReceipt{}, err
	}
	if _, err := q.GetWorkerRoundByJob(ctx, start.JobID); err == nil {
		return RoundStartReceipt{}, ErrJobBinding
	} else if !db.IsNoRows(err) {
		return RoundStartReceipt{}, err
	}
	charterJSON := w.CharterJson
	agent, mode := w.AgentType, w.ScopeMode
	if start.Goal != "" || start.AgentType != "" {
		if start.AgentType != "" {
			agent, mode = start.AgentType, start.ScopeMode
		}
		if start.Goal != "" {
			charterJSON, err = encodeCharter(api.WorkerTaskCharter{Goal: start.Goal})
			if err != nil {
				return RoundStartReceipt{}, err
			}
		}
		if _, err := q.UpdateWorkerProfile(ctx, db.UpdateWorkerProfileParams{AgentType: agent, ScopeMode: mode, CharterJson: charterJSON, UpdatedAt: now, ID: w.ID}); err != nil {
			return RoundStartReceipt{}, err
		}
		if start.AgentType != "" && start.AgentType != w.AgentType {
			n, err := q.UpdateWorkerChildSessionAgent(ctx, db.UpdateWorkerChildSessionAgentParams{
				AgentType: nullString(agent), UpdatedAt: now, ID: w.ChildSessionID.String, ParentSessionID: nullString(w.SessionID),
			})
			if err != nil {
				return RoundStartReceipt{}, err
			}
			if n != 1 {
				return RoundStartReceipt{}, ErrJobBinding
			}
		}
	}
	seq, err := q.AllocateWorkerMessageSeq(ctx, db.AllocateWorkerMessageSeqParams{UpdatedAt: now, ID: w.ID})
	if err != nil {
		return RoundStartReceipt{}, err
	}
	ordinal, err := q.AllocateWorkerRoundOrdinal(ctx, db.AllocateWorkerRoundOrdinalParams{UpdatedAt: now, ID: w.ID})
	if err != nil {
		return RoundStartReceipt{}, err
	}
	if err := q.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
		WorkerID: w.ID, Ordinal: ordinal, JobID: start.JobID,
		InstructionFirstSeq: nullInt(seq), InstructionLastSeq: nullInt(seq),
		ExecutionTarget: start.ExecutionTarget, ReviewSubjectJson: string(start.ReviewSubject),
		OperationID: op.ID, CreatedAt: now, Brief: decodeCharter(charterJSON).Goal,
	}); err != nil {
		return RoundStartReceipt{}, err
	}
	if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
		ID: uuid.Must(uuid.NewV7()).String(), WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
		RecipientRole: string(RoleWorker), RoundOrdinal: sql.NullInt64{Int64: ordinal, Valid: true}, Body: start.Instruction,
		OperationID: op.ID, CreatedAt: now,
	}); err != nil {
		return RoundStartReceipt{}, err
	}
	var accountedResultID string
	if resultID := strings.TrimSpace(start.AccountResultID); resultID != "" {
		written, err := accountResultInTx(ctx, q, tx, now, actor, Op{ID: op.ID + ":account"}, resultID)
		if err != nil {
			return RoundStartReceipt{}, err
		}
		if written {
			accountedResultID = resultID
		}
	}
	return RoundStartReceipt{
		RoundReceipt:      RoundReceipt{WorkerID: w.ID, Ordinal: ordinal, JobID: start.JobID},
		WorkerName:        w.Name,
		AgentType:         agent,
		ChildSessionID:    job.ChildSessionID,
		InstructionSeq:    seq,
		AccountedResultID: accountedResultID,
	}, nil
}

// RoundByJob finds the round a job runs, for the host paths that run and
// settle jobs. ok is false for a job that runs no worker round.
func (s *Store) RoundByJob(ctx context.Context, jobID string) (Round, bool, error) {
	r, err := s.q.ReadWorkerRoundByJob(ctx, strings.TrimSpace(jobID))
	if db.IsNoRows(err) {
		return Round{}, false, nil
	}
	if err != nil {
		return Round{}, false, err
	}
	return resultRound(db.ListWorkerRoundsRow(r)), true, nil
}

// LatestRoundJob is the job of the latest round of the worker that ran jobID,
// or jobID itself when it ran no worker round: a long-lived producer is ready
// on its latest round.
func (s *Store) LatestRoundJob(ctx context.Context, jobID string) (string, error) {
	return s.q.LatestRoundJobForJob(ctx, strings.TrimSpace(jobID))
}

// JobNames are what a coordinator calls a job: its worker and, once its round
// settles, the result handle, what became of those changes (landed, rejected,
// shelved, or empty while open), and whether the result is accounted for.
type JobNames struct {
	Worker    string
	Handle    string
	Change    string
	Accounted bool
}

// NamesByJob finds the worker and result a job belongs to, for refusals about
// that job. ok is false for a job that runs no worker round.
func (s *Store) NamesByJob(ctx context.Context, jobID string) (JobNames, bool, error) {
	row, err := s.q.GetWorkerJobNames(ctx, strings.TrimSpace(jobID))
	if db.IsNoRows(err) {
		return JobNames{}, false, nil
	}
	if err != nil {
		return JobNames{}, false, err
	}
	return JobNames{
		Worker:    row.Name,
		Handle:    row.ResultID,
		Change:    row.ChangeState,
		Accounted: row.AccountedAt != "",
	}, true, nil
}

// MaxPageRounds bounds one round-history page; maxUnaccountedScan bounds how
// many unaccounted results one state read inspects.
const (
	MaxPageRounds      = 20
	maxRoundQueryLimit = 64
	maxUnaccountedScan = 64
)

// RoundsBefore lists up to limit rounds of a worker before beforeOrdinal,
// newest first.
func (s *Store) RoundsBefore(ctx context.Context, actor Actor, workerID string, beforeOrdinal int64, limit int) ([]Round, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = MaxPageRounds
	} else if limit > maxRoundQueryLimit {
		limit = maxRoundQueryLimit
	}
	if beforeOrdinal <= 0 {
		beforeOrdinal = w.NextRoundOrdinal
	}
	rows, err := s.q.ListWorkerRoundsBefore(ctx, db.ListWorkerRoundsBeforeParams{
		WorkerID: w.ID, BeforeOrdinal: beforeOrdinal, PageLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Round, 0, len(rows))
	for _, r := range rows {
		round := resultRound(db.ListWorkerRoundsRow(r))
		out = append(out, round)
	}
	return out, nil
}

// LatestSettledResult returns the newest settled round that recorded a result.
func (s *Store) LatestSettledResult(ctx context.Context, actor Actor, workerID string) (Round, Disposition, bool, error) {
	if err := actor.check(); err != nil {
		return Round{}, Disposition{}, false, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return Round{}, Disposition{}, false, err
	}
	return latestSettledResult(ctx, s.q, w.ID)
}

func latestSettledResult(ctx context.Context, q *db.Queries, workerID string) (Round, Disposition, bool, error) {
	r, err := q.GetLatestSettledWorkerResultRound(ctx, workerID)
	if db.IsNoRows(err) {
		return Round{}, Disposition{}, false, nil
	}
	if err != nil {
		return Round{}, Disposition{}, false, err
	}
	round := roundFromRow(db.WorkerRounds{
		WorkerID: r.WorkerID, Ordinal: r.Ordinal, JobID: r.JobID, InstructionFirstSeq: r.InstructionFirstSeq,
		InstructionLastSeq: r.InstructionLastSeq, ExecutionTarget: r.ExecutionTarget, ReviewSubjectJson: r.ReviewSubjectJson,
		OperationID: r.OperationID, CreatedAt: r.CreatedAt, SettledAt: r.SettledAt, CheckpointID: r.CheckpointID, LegacyFolderHolders: r.LegacyFolderHolders, StartCheckpointID: r.StartCheckpointID, Brief: r.Brief,
	})
	round.ResultID, round.changed, round.FileResult = r.ResultID, r.Changed, r.FileResult
	disp := Disposition{ResultID: r.ResultID, WorkerID: r.WorkerID, ChangeState: r.ChangeState, AccountedAt: r.AccountedAt}
	if r.ChangeState == ChangeShelved {
		dRow, err := q.GetWorkerResultDisposition(ctx, r.ResultID)
		if err != nil && !db.IsNoRows(err) {
			return Round{}, Disposition{}, false, err
		}
		disp.ShelveReason = dRow.ShelveReason
	}
	return round, disp, true, nil
}

// StateSummary carries the bounded facts a worker's state and roster row
// derive from without scanning every historical round.
type StateSummary struct {
	HasRounds            bool
	HasSettledRound      bool
	HasReviewerRound     bool
	HasOpenChanges       bool
	HasShelvedChanges    bool
	LatestRound          *Round
	LatestResult         *Round
	LatestResultDisp     Disposition
	LatestChangedSettled *Round
	LatestChangedDisp    Disposition
	UnaccountedJobs      []string
}

// ReadStateSummary gathers a worker's state summary with bounded SQL queries.
func (s *Store) ReadStateSummary(ctx context.Context, actor Actor, workerID string) (StateSummary, error) {
	if err := actor.check(); err != nil {
		return StateSummary{}, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return StateSummary{}, err
	}
	raw, err := s.q.GetWorkerStateSummary(ctx, w.ID)
	if err != nil {
		return StateSummary{}, err
	}
	out := StateSummary{
		HasRounds:         raw.HasRounds != 0,
		HasSettledRound:   raw.HasSettledRound != 0,
		HasReviewerRound:  raw.HasReviewerRound != 0,
		HasOpenChanges:    raw.HasOpenChanges != 0,
		HasShelvedChanges: raw.HasShelvedChanges != 0,
	}
	if !out.HasRounds {
		return out, nil
	}
	latestRows, err := s.q.ListWorkerRoundsBefore(ctx, db.ListWorkerRoundsBeforeParams{
		WorkerID: w.ID, BeforeOrdinal: w.NextRoundOrdinal, PageLimit: 1,
	})
	if err != nil {
		return StateSummary{}, err
	}
	if len(latestRows) > 0 {
		r := latestRows[0]
		round := resultRound(db.ListWorkerRoundsRow(r))
		out.LatestRound = &round
	}
	if resRound, resDisp, ok, err := latestSettledResult(ctx, s.q, w.ID); err != nil {
		return StateSummary{}, err
	} else if ok {
		out.LatestResult = &resRound
		out.LatestResultDisp = resDisp
	}
	if changed, err := s.q.GetLatestSettledChangedWorkerRoundBefore(ctx, db.GetLatestSettledChangedWorkerRoundBeforeParams{
		WorkerID: w.ID, BeforeOrdinal: w.NextRoundOrdinal,
	}); err == nil {
		out.LatestChangedSettled = &Round{
			WorkerID: w.ID, Ordinal: changed.Ordinal, JobID: changed.JobID,
			ResultID: changed.ResultID, SettledAt: changed.SettledAt, CheckpointID: changed.CheckpointID.String,
			legacyFolderHolders: changed.LegacyFolderHolders, changed: changed.Changed, FileResult: changed.FileResult,
		}
		out.LatestChangedDisp = Disposition{ResultID: changed.ResultID, WorkerID: w.ID, ChangeState: changed.ChangeState}
	} else if !db.IsNoRows(err) {
		return StateSummary{}, err
	}
	jobs, err := s.q.ListUnaccountedWorkerResultJobs(ctx, db.ListUnaccountedWorkerResultJobsParams{
		WorkerID: w.ID, PageLimit: maxUnaccountedScan,
	})
	if err != nil {
		return StateSummary{}, err
	}
	out.UnaccountedJobs = jobs
	return out, nil
}

// RoundProvenance identifies a job's worker, round ordinal, workflow work ID,
// and latest worker-to-coordinator message sequence.
type RoundProvenance struct {
	Worker         string
	Ordinal        int64
	WorkflowWorkID string
	LatestSentSeq  int64
}

// RoundProvenanceByJob resolves provenance facts for a round notice.
func (s *Store) RoundProvenanceByJob(ctx context.Context, jobID string) (RoundProvenance, bool, error) {
	row, err := s.q.GetWorkerRoundProvenanceByJob(ctx, strings.TrimSpace(jobID))
	if db.IsNoRows(err) {
		return RoundProvenance{}, false, nil
	}
	if err != nil {
		return RoundProvenance{}, false, err
	}
	return RoundProvenance{
		Worker: row.Name, Ordinal: row.Ordinal,
		WorkflowWorkID: row.WorkflowWorkID, LatestSentSeq: row.LatestSentSeq,
	}, true, nil
}

// NameByJob names the worker whose round a job runs, for host copy that
// reports on jobs. ok is false for a job that runs no worker round.
func (s *Store) NameByJob(ctx context.Context, jobID string) (string, bool, error) {
	name, err := s.q.GetWorkerNameByJob(ctx, strings.TrimSpace(jobID))
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return name, err == nil, err
}
