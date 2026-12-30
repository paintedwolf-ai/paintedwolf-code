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
	// StartedBy names what caused this round to start: dispatch, instruction, or continuation.
	StartedBy api.WorkerRoundStartedBy `json:"started_by,omitempty"`
	// NextRound is the round ordinal admitted in this round's settlement; zero when none was.
	NextRound int64 `json:"next_round,omitempty"`
	// NextRefused is why a next round called for at settlement was not admitted.
	NextRefused api.WorkerRoundNextRefused `json:"next_refused,omitempty"`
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
		StartedBy: api.WorkerRoundStartedBy(r.StartedBy), NextRound: r.NextRound.Int64, NextRefused: api.WorkerRoundNextRefused(r.NextRefused),
	}
}

func validRoundStartedBy(b api.WorkerRoundStartedBy) bool {
	return b == api.WorkerRoundStartedByDispatch || b == api.WorkerRoundStartedByInstruction || b == api.WorkerRoundStartedByContinuation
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
		StartedBy: r.StartedBy, NextRound: r.NextRound, NextRefused: r.NextRefused,
	})
	round.ResultID, round.changed, round.FileResult = r.ResultID, r.Changed, r.FileResult
	return round
}

// RoundSpec admits a round on a job. When Instruction is non-empty, admission
// writes that coordinator message and binds it as the round's starting
// instruction range. A non-empty Goal replaces the worker's charter; a
// non-empty AgentType and ScopeMode change the worker's profile and child
// session agent together.
type RoundSpec struct {
	JobID               string                   `json:"job_id"`
	BaseResultID        string                   `json:"base_result_id,omitempty"`
	StartedBy           api.WorkerRoundStartedBy `json:"started_by,omitempty"`
	InstructionFirstSeq int64                    `json:"instruction_first_seq,omitempty"`
	InstructionLastSeq  int64                    `json:"instruction_last_seq,omitempty"`
	ExecutionTarget     string                   `json:"execution_target"`
	ReviewSubject       json.RawMessage          `json:"review_subject,omitempty"`
	Instruction         string                   `json:"instruction,omitempty"`
	Goal                string                   `json:"goal,omitempty"`
	AgentType           string                   `json:"agent_type,omitempty"`
	ScopeMode           string                   `json:"scope_mode,omitempty"`
	// Observed is the round the sender last saw, as on MessageSpec.
	Observed *int64 `json:"-"`
	// Accounts is the result this round answers; admission accounts for it
	// when nothing has yet.
	Accounts string `json:"-"`
}

// RoundReceipt names an admitted round and, when admission wrote a starting
// coordinator instruction, its sequence number.
type RoundReceipt struct {
	AgentType      string `json:"agent_type"`
	ChildSessionID string `json:"child_session_id,omitempty"`
	WorkerID       string `json:"worker_id"`
	Ordinal        int64  `json:"ordinal"`
	JobID          string `json:"job_id"`
	InstructionSeq int64  `json:"instruction_seq,omitempty"`
	// Accounted is the result admission accounted for, and AccountedJob its job.
	Accounted    string `json:"accounted,omitempty"`
	AccountedJob string `json:"accounted_job,omitempty"`
	// UnseenRounds counts the earlier rounds of a worker without a chat; the
	// chat this round opens holds none of them.
	UnseenRounds int64 `json:"unseen_rounds,omitempty"`
}

func normalizeRoundSpec(spec RoundSpec, role Role) (RoundSpec, error) {
	spec.JobID = strings.TrimSpace(spec.JobID)
	spec.BaseResultID = strings.TrimSpace(spec.BaseResultID)
	spec.Instruction = strings.TrimSpace(spec.Instruction)
	spec.Goal = strings.TrimSpace(spec.Goal)
	spec.AgentType = strings.TrimSpace(spec.AgentType)
	if _, _, err := DecodeReviewSubject(spec.JobID, string(spec.ReviewSubject)); err != nil {
		return RoundSpec{}, fmt.Errorf("%w: %w", ErrInvalidRound, err)
	}
	if spec.StartedBy == "" {
		if spec.Instruction != "" {
			spec.StartedBy = api.WorkerRoundStartedByInstruction
		} else {
			spec.StartedBy = api.WorkerRoundStartedByDispatch
		}
	}
	if !validRoundStartedBy(spec.StartedBy) || spec.JobID == "" || !knownExecutionTarget(spec.ExecutionTarget) ||
		(len(spec.ReviewSubject) > 0 && !json.Valid(spec.ReviewSubject)) {
		return RoundSpec{}, ErrInvalidRound
	}
	if (spec.AgentType == "") != (spec.ScopeMode == "") || (spec.ScopeMode != "" && spec.ScopeMode != ScopeRead && spec.ScopeMode != ScopeWrite) {
		return RoundSpec{}, ErrInvalidProfile
	}
	if spec.Instruction != "" {
		if spec.StartedBy != api.WorkerRoundStartedByInstruction || role == RoleHost || spec.InstructionFirstSeq != 0 || spec.InstructionLastSeq != 0 {
			return RoundSpec{}, ErrInvalidRound
		}
	} else if (spec.InstructionFirstSeq == 0) != (spec.InstructionLastSeq == 0) || spec.InstructionLastSeq < spec.InstructionFirstSeq {
		return RoundSpec{}, ErrInvalidRound
	}
	if (spec.StartedBy == api.WorkerRoundStartedByContinuation || role == RoleHost) && (spec.Goal != "" || spec.AgentType != "") {
		return RoundSpec{}, ErrInvalidRound
	}
	return spec, nil
}

// AdmitRound records a new round in its own operation transaction. A worker
// has at most one unsettled round, and its job must belong to the worker's
// sessions.
func (s *Store) AdmitRound(ctx context.Context, actor Actor, op Op, workerID string, spec RoundSpec) (RoundReceipt, error) {
	spec, err := normalizeRoundSpec(spec, actor.Role)
	if err != nil {
		return RoundReceipt{}, err
	}
	return run(ctx, s, actor, op, "admit_round", []any{workerID, spec}, func(q *db.Queries, _ *sql.Tx) (RoundReceipt, error) {
		return s.admitRoundWithQueries(ctx, q, actor, op.ID, workerID, spec)
	})
}

// AdmitRoundTx records a new round inside a caller-owned transaction. It is
// shared by coordinator dispatch, instruct_worker, and host settlement.
func (s *Store) AdmitRoundTx(ctx context.Context, tx *sql.Tx, actor Actor, opID, workerID string, spec RoundSpec) (RoundReceipt, error) {
	if err := actor.check(); err != nil {
		return RoundReceipt{}, err
	}
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return RoundReceipt{}, ErrOperationRequired
	}
	spec, err := normalizeRoundSpec(spec, actor.Role)
	if err != nil {
		return RoundReceipt{}, err
	}
	return s.admitRoundWithQueries(ctx, s.q.WithTx(tx), actor, opID, workerID, spec)
}

func (s *Store) admitRoundWithQueries(ctx context.Context, q *db.Queries, actor Actor, opID, workerID string, spec RoundSpec) (RoundReceipt, error) {
	// Every later refusal leaves the job without a round.
	if _, err := q.GetWorkerRoundByJob(ctx, spec.JobID); err == nil {
		return RoundReceipt{}, ErrJobHasRound
	} else if !db.IsNoRows(err) {
		return RoundReceipt{}, err
	}
	w, err := admissionWorker(ctx, q, actor, workerID)
	if err != nil {
		return RoundReceipt{}, err
	}
	if err := checkObservedRound(ctx, q, w.ID, spec.Observed); err != nil {
		return RoundReceipt{}, err
	}
	if spec.Instruction != "" {
		if err := checkMessageSize(Message{Seq: w.NextMessageSeq, Body: spec.Instruction}, ""); err != nil {
			return RoundReceipt{}, err
		}
	}
	if _, err := q.GetUnsettledWorkerRound(ctx, w.ID); err == nil {
		return RoundReceipt{}, ErrRoundUnsettled
	} else if !db.IsNoRows(err) {
		return RoundReceipt{}, err
	}
	job, err := q.GetWorkerJob(ctx, spec.JobID)
	if db.IsNoRows(err) {
		return RoundReceipt{}, ErrJobBinding
	}
	if err != nil {
		return RoundReceipt{}, err
	}
	child := db.StringFromNull(job.ChildSessionID)
	if db.StringFromNull(job.ParentSessionID) != w.SessionID || (child != "" && w.ChildSessionID.Valid && child != w.ChildSessionID.String) {
		return RoundReceipt{}, ErrJobBinding
	}
	if err := runstate.RequireOpenRun(ctx, q, db.StringFromNull(job.WorkflowRunID)); err != nil {
		return RoundReceipt{}, err
	}
	// Nothing settles a round admitted after its job ended.
	if jobEnded(job) {
		return RoundReceipt{}, ErrJobEnded
	}
	if spec.Instruction == "" && spec.InstructionLastSeq >= w.NextMessageSeq {
		return RoundReceipt{}, ErrInvalidRound
	}
	now := s.stamp()
	charterJSON, err := applyRoundProfileChange(ctx, q, w, spec, now)
	if err != nil {
		return RoundReceipt{}, err
	}
	firstSeq, lastSeq := spec.InstructionFirstSeq, spec.InstructionLastSeq
	var seq int64
	if spec.Instruction != "" {
		seq, err = q.AllocateWorkerMessageSeq(ctx, db.AllocateWorkerMessageSeqParams{UpdatedAt: now, ID: w.ID})
		if err != nil {
			return RoundReceipt{}, err
		}
		firstSeq, lastSeq = seq, seq
	}
	var opening OutstandingPage
	if spec.Instruction == "" {
		opening, err = listOutstandingWithQueries(ctx, q, w.ID, RoleWorker, "", w.ChildSessionID.String, 0, sql.NullInt64{}, sql.NullInt64{}, false, MaxFrameInstructions, MaxFrameInstructionBytes-frameInstructionsHeaderBytes)
		if err != nil {
			return RoundReceipt{}, err
		}
		if firstSeq == 0 && len(opening.Messages) > 0 {
			firstSeq = opening.Messages[0].Seq
			lastSeq = opening.Messages[len(opening.Messages)-1].Seq
		}
	}
	ordinal, err := q.AllocateWorkerRoundOrdinal(ctx, db.AllocateWorkerRoundOrdinalParams{UpdatedAt: now, ID: w.ID})
	if err != nil {
		return RoundReceipt{}, err
	}
	if err := q.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
		WorkerID: w.ID, Ordinal: ordinal, JobID: spec.JobID,
		InstructionFirstSeq: nullInt(firstSeq), InstructionLastSeq: nullInt(lastSeq),
		ExecutionTarget: spec.ExecutionTarget, ReviewSubjectJson: string(spec.ReviewSubject),
		OperationID: opID, CreatedAt: now, Brief: decodeCharter(charterJSON).Goal,
		StartedBy: string(spec.StartedBy),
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
				WorkerID: w.ID, BaseResultID: nullString(spec.BaseResultID), OperationID: opID, CreatedAt: now,
			}); err != nil {
				return RoundReceipt{}, err
			}
		case existingBase != spec.BaseResultID:
			return RoundReceipt{}, ErrBaseResultMismatch
		}
	}
	if spec.Instruction != "" {
		if err := q.InsertWorkerMessage(ctx, db.InsertWorkerMessageParams{
			ID: uuid.Must(uuid.NewV7()).String(), WorkerID: w.ID, Seq: seq, SenderRole: string(actor.Role), SenderID: actor.PrincipalID,
			RecipientRole: string(RoleWorker), RoundOrdinal: sql.NullInt64{Int64: ordinal, Valid: true}, Body: spec.Instruction,
			OperationID: opID, CreatedAt: now,
		}); err != nil {
			return RoundReceipt{}, err
		}
		opening, err = listOutstandingWithQueries(ctx, q, w.ID, RoleWorker, "", w.ChildSessionID.String, 0, sql.NullInt64{}, sql.NullInt64{}, false, MaxFrameInstructions, MaxFrameInstructionBytes-frameInstructionsHeaderBytes)
		if err != nil {
			return RoundReceipt{}, err
		}
	}
	for _, m := range opening.Messages {
		if err := q.InsertWorkerRoundOpening(ctx, db.InsertWorkerRoundOpeningParams{
			WorkerID: w.ID, Round: ordinal, Seq: m.Seq,
		}); err != nil {
			return RoundReceipt{}, err
		}
	}
	receipt := RoundReceipt{
		WorkerID: w.ID, Ordinal: ordinal, JobID: spec.JobID, InstructionSeq: seq,
		AgentType: w.AgentType, ChildSessionID: child,
	}
	if spec.AgentType != "" {
		receipt.AgentType = spec.AgentType
	}
	if !w.ChildSessionID.Valid {
		receipt.UnseenRounds = ordinal - 1
	}
	if spec.Accounts == "" {
		return receipt, nil
	}
	owner, result, err := resultOwner(ctx, q, actor, spec.Accounts)
	if err != nil {
		return RoundReceipt{}, err
	}
	if owner.ID != w.ID {
		return RoundReceipt{}, ErrInvalidRound
	}
	accounted, err := q.AccountWorkerResult(ctx, db.AccountWorkerResultParams{
		ResultID: spec.Accounts, WorkerID: w.ID, OperationID: opID, AccountedAt: nullString(now),
	})
	if err != nil {
		return RoundReceipt{}, err
	}
	if accounted == 1 {
		receipt.Accounted, receipt.AccountedJob = spec.Accounts, result.WorkerJobID
	}
	return receipt, nil
}

func jobEnded(job db.WorkerJobs) bool {
	switch api.WorkerStatus(job.Status) {
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		return true
	case api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusRunning, api.WorkerStatusWaiting:
	}
	return job.CancelRequestedAt.Valid
}

func admissionWorker(ctx context.Context, q *db.Queries, actor Actor, workerID string) (db.Workers, error) {
	if actor.Role == RoleHost {
		w, err := q.GetWorker(ctx, strings.TrimSpace(workerID))
		if db.IsNoRows(err) {
			return db.Workers{}, ErrWorkerNotFound
		}
		if err != nil {
			return db.Workers{}, err
		}
		if w.SessionID != actor.SessionID {
			return db.Workers{}, ErrWorkerNotFound
		}
		if w.ClosedAt.Valid {
			return db.Workers{}, ErrWorkerClosed
		}
		return w, nil
	}
	return coordinatorWorker(ctx, q, actor, workerID)
}

func applyRoundProfileChange(ctx context.Context, q *db.Queries, w db.Workers, spec RoundSpec, now string) (string, error) {
	charterJSON := w.CharterJson
	if spec.Goal == "" && spec.AgentType == "" {
		return charterJSON, nil
	}
	agent, mode := w.AgentType, w.ScopeMode
	if spec.AgentType != "" {
		agent, mode = spec.AgentType, spec.ScopeMode
	}
	if spec.Goal != "" {
		var err error
		charterJSON, err = encodeCharter(api.WorkerTaskCharter{Goal: spec.Goal})
		if err != nil {
			return "", err
		}
	}
	if _, err := q.UpdateWorkerProfile(ctx, db.UpdateWorkerProfileParams{
		AgentType: agent, ScopeMode: mode, CharterJson: charterJSON, UpdatedAt: now, ID: w.ID,
	}); err != nil {
		return "", err
	}
	if spec.AgentType != "" && spec.AgentType != w.AgentType {
		if !w.ChildSessionID.Valid {
			return "", ErrJobBinding
		}
		n, err := q.UpdateWorkerChildSessionAgent(ctx, db.UpdateWorkerChildSessionAgentParams{
			AgentType: nullString(agent), UpdatedAt: now, ID: w.ChildSessionID.String, ParentSessionID: nullString(w.SessionID),
		})
		if err != nil {
			return "", err
		}
		if n != 1 {
			return "", ErrJobBinding
		}
	}
	return charterJSON, nil
}

// StartWorkerRequest describes one atomic worker+job+round start.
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
	BeforeCreate     func(ctx context.Context, tx *StartWorkerTx) error
	InsertJob        func(ctx context.Context, tx *sql.Tx) error
	AnnounceJob      func(ctx context.Context, tx *sql.Tx) error
}

// StartWorkerResult names the worker and round started by StartWorkerRound.
type StartWorkerResult struct {
	Worker WorkerReceipt
	Round  RoundReceipt
}

// StartWorkerRound atomically supersedes any earlier worker (via BeforeCreate)
// or updates a planned worker's charter (via Charter), creates a new worker
// when ExistingWorkerID is empty, inserts its job row via InsertJob, admits
// the worker's round, and—for a review or follow-up instruction—accounts
// for the prior result in a single SQLite transaction.
func (s *Store) StartWorkerRound(ctx context.Context, req StartWorkerRequest) (StartWorkerResult, error) {
	if req.InsertJob == nil {
		return StartWorkerResult{}, ErrJobBinding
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
	spec, err := normalizeRoundSpec(req.RoundSpec, req.Actor.Role)
	if err != nil {
		return StartWorkerResult{}, err
	}
	reviewSubject, review, err := DecodeReviewSubject(spec.JobID, string(spec.ReviewSubject))
	if err != nil {
		return StartWorkerResult{}, fmt.Errorf("%w: %w", ErrInvalidRound, err)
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
	roundReceipt, err := runInTx(ctx, q, now, req.Actor, req.RoundOp, "admit_round", []any{workerReceipt.WorkerID, spec}, tx, func(q *db.Queries, tx *sql.Tx) (RoundReceipt, error) {
		if err := req.InsertJob(ctx, tx); err != nil {
			return RoundReceipt{}, err
		}
		rec, err := s.admitRoundWithQueries(ctx, q, req.Actor, req.RoundOp.ID, workerReceipt.WorkerID, spec)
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
	if review && spec.StartedBy == api.WorkerRoundStartedByDispatch {
		if _, err := accountResultInTx(ctx, q, tx, now, req.Actor, req.ReviewOp, reviewSubject.ResultID); err != nil {
			return StartWorkerResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return StartWorkerResult{}, err
	}
	return StartWorkerResult{Worker: workerReceipt, Round: roundReceipt}, nil
}

// Rounds lists a worker's rounds in order.
func (s *Store) Rounds(ctx context.Context, actor Actor, workerID string) ([]Round, error) {
	return actorRounds(ctx, s.q, actor, workerID)
}

// AdmissionRefused reports an admission the records turned down, so the round
// was not recorded and its job has none. A storage error does not say that.
func AdmissionRefused(err error) bool {
	var moved *RoundMovedError
	if errors.As(err, &moved) {
		return true
	}
	return runstate.RunCannotContinue(err) || errors.Is(err, runstate.ErrNotFound) || errors.Is(err, ErrRoundUnsettled) || errors.Is(err, ErrWorkerClosed) ||
		errors.Is(err, ErrMessageTooLarge) || errors.Is(err, ErrInvalidRound) || errors.Is(err, ErrWorkerNotFound) || errors.Is(err, ErrJobBinding)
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
		round.ResultID = r.ResultID
		out = append(out, round)
	}
	return out, nil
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

// AdmittedBySettlement reports whether jobID's round was admitted by an earlier
// round's settlement (that earlier round's next_round names this round).
func (s *Store) AdmittedBySettlement(ctx context.Context, jobID string) (bool, error) {
	if s == nil {
		return false, nil
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false, nil
	}
	n, err := s.q.IsSettlementAdmittedRoundJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	return n != 0, nil
}

// SettlementRoundStartedBy reports whether jobID's round was admitted by an
// earlier round's settlement and, if so, what started it (continuation or
// instruction).
func (s *Store) SettlementRoundStartedBy(ctx context.Context, jobID string) (api.WorkerRoundStartedBy, bool, error) {
	admitted, err := s.AdmittedBySettlement(ctx, jobID)
	if err != nil || !admitted {
		return "", false, err
	}
	round, ok, err := s.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return "", false, err
	}
	return round.StartedBy, true, nil
}

// ProducerState describes the assignment facts of the worker that ran a
// prerequisite job: its latest round job, whether that round is unsettled,
// whether any settled result still has changes open or shelved, and the change
// state of its latest settled result that changed anything.
type ProducerState struct {
	LatestJobID          string
	LatestRoundUnsettled bool
	HasUnlandedChanges   bool
	LatestChangedState   string
}

// Facts combines the state with its latest round job, which is what decides
// whether the assignment is ready for dependents.
func (p ProducerState) Facts(latest *api.WorkerTask) api.WorkerAssignmentFacts {
	return api.WorkerAssignmentFacts{
		LatestJob:            latest,
		LatestRoundUnsettled: p.LatestRoundUnsettled,
		HasUnlandedChanges:   p.HasUnlandedChanges,
		LatestChangedState:   p.LatestChangedState,
	}
}

// ProducerStateForJob reads the assignment state of the worker that ran jobID,
// or jobID itself with empty/false flags when it ran no worker round.
func (s *Store) ProducerStateForJob(ctx context.Context, jobID string) (ProducerState, error) {
	return ProducerStateFromQueries(ctx, s.q, jobID)
}

// ProducerStateFromQueries reads ProducerState directly through db.Queries.
func ProducerStateFromQueries(ctx context.Context, q *db.Queries, jobID string) (ProducerState, error) {
	row, err := q.ProducerAssignmentStateForJob(ctx, strings.TrimSpace(jobID))
	if err != nil {
		return ProducerState{}, err
	}
	return ProducerState{
		LatestJobID:          row.LatestJobID,
		LatestRoundUnsettled: row.LatestRoundUnsettled != 0,
		HasUnlandedChanges:   row.HasUnlandedChanges != 0,
		LatestChangedState:   row.LatestChangedState,
	}, nil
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
		StartedBy: r.StartedBy, NextRound: r.NextRound, NextRefused: r.NextRefused,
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
