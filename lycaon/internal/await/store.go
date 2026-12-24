// Package await persists agent wait leases independently of prompt execution.
package await

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrGenerationMismatch reports that the parent session's durable worker
// generation changed before a wait lease arm or settlement could commit.
var ErrGenerationMismatch = errors.New("parent worker generation changed before lease commit")

// ErrProgressVersionMismatch reports that the session's durable progress
// document version changed before ordinary idle settlement could commit.
var ErrProgressVersionMismatch = errors.New("session progress document version changed before idle settlement")

// ParentGenerationGuard constrains a lease arm or winner settlement inside the
// SQLite writer transaction to the parent worker generation observed during
// state evaluation.
type ParentGenerationGuard struct {
	ParentSessionID string
	Expected        int64
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// IdleSettlementGuard names the parent worker generation and session progress
// document version an idle settlement observed. VerifyIdleSettlement compares
// them in one read transaction; the caller re-checks after registering the
// sleep, so a change that commits between the two is still caught.
type IdleSettlementGuard struct {
	ParentSessionID         string
	ExpectedWorkerGen       int64
	CheckWorkerGen          bool
	ProgressSessionID       string
	ExpectedProgressVersion int64
	CheckProgressVersion    bool
}

// ParentGenerationFromTx reads the durable monotonic worker generation for
// parentSessionID inside an active SQLite transaction.
func ParentGenerationFromTx(ctx context.Context, tx *sql.Tx, parentSessionID string) (int64, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if tx == nil || parentSessionID == "" {
		return 0, nil
	}
	return db.New(tx).GetWorkerParentGeneration(ctx, parentSessionID)
}

func verifyParentGenerationTx(ctx context.Context, tx *sql.Tx, guard *ParentGenerationGuard) error {
	if guard == nil || strings.TrimSpace(guard.ParentSessionID) == "" {
		return nil
	}
	current, err := ParentGenerationFromTx(ctx, tx, guard.ParentSessionID)
	if err != nil {
		return err
	}
	if current != guard.Expected {
		return ErrGenerationMismatch
	}
	return nil
}

type CalendarSpec struct {
	Days  []string `json:"days"`
	Times []string `json:"times"`
}

// WorkerClaim identifies one worker wake before its result is looked up.
type WorkerClaim struct {
	JobID   string
	Attempt int
}

type BatchClaims map[WorkerClaim]struct{}

// AllWorkersIdle identifies a whole-set worker resume.
const AllWorkersIdle = "all_workers_idle"

// OverlayPromotePending identifies a pending worker overlay promotion condition.
const OverlayPromotePending = "overlay_promote_pending"

type Condition struct {
	Kind         string        `json:"kind"`
	Outcome      Outcome       `json:"outcome,omitempty"`
	Code         string        `json:"code,omitempty"`
	Handles      []string      `json:"handles,omitempty"`
	Handle       string        `json:"handle,omitempty"`
	Cursor       *int64        `json:"cursor,omitempty"`
	URL          string        `json:"url,omitempty"`
	Method       string        `json:"method,omitempty"`
	StatusMin    int           `json:"status_min,omitempty"`
	StatusMax    int           `json:"status_max,omitempty"`
	Host         string        `json:"host,omitempty"`
	Port         uint16        `json:"port,omitempty"`
	Root         string        `json:"root,omitempty"`
	Path         string        `json:"path,omitempty"`
	Glob         string        `json:"glob,omitempty"`
	IncludeOwn   bool          `json:"include_own,omitempty"`
	Ref          string        `json:"ref,omitempty"`
	DelayMS      int64         `json:"delay_ms,omitempty"`
	EveryMinutes int64         `json:"every_minutes,omitempty"`
	At           string        `json:"at,omitempty"`
	TimeZone     string        `json:"time_zone,omitempty"`
	Calendar     *CalendarSpec `json:"calendar,omitempty"`
	// ProgramID names the command program a parked call waits on.
	ProgramID string `json:"program_id,omitempty"`
	// ProgramResume is the program owner's record of how to continue the
	// program if the host loses it.
	ProgramResume json.RawMessage `json:"program_resume,omitempty"`
	// Report is the host's account of a settled wake: how a job or a parked
	// program ended, or what the kernel refused a job while it runs.
	Report string `json:"report,omitempty"`
}

type Lease struct {
	ID            string
	SessionID     string
	RootSessionID string
	ProjectID     string
	ProjectDir    string
	ToolCallID    string
	WorkerJobID   string
	ProfileID     string
	Status        string
	Deadline      time.Time
	// UntilComplete waits for process completion or refusal up to Deadline.
	UntilComplete bool
	Conditions    []Condition
	Winner        Condition
	LoopbackPorts []uint16
	Reason        string
}

type Store struct{ DB db.Handle }

// ParentSessionsWithWorkerState returns the distinct parent sessions that boot
// recovery must read: those with an unsettled job, an undelivered settled
// outcome, an unaccounted result, a pending decision or an unresolved overlay.
// These are the categories a parent reading counts as outstanding, and the job
// status sets come from api.WorkerStatus, so a new status lands in one of them.
func (s *Store) ParentSessionsWithWorkerState(ctx context.Context) ([]string, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	var unsettled, settled []any
	for _, status := range api.AllWorkerStatusValues() {
		if status.IsTerminal() {
			settled = append(settled, string(status))
		} else {
			unsettled = append(unsettled, string(status))
		}
	}
	args := append(append(append([]any{}, unsettled...), settled...), string(api.WorkerStatusComplete), string(api.WorkerMergeStatusPending))
	rows, err := s.DB.QueryContext(ctx, `
		SELECT DISTINCT parent_session_id FROM (
			SELECT wj.parent_session_id
			FROM worker_jobs wj
			WHERE COALESCE(wj.parent_session_id, '') != ''
			  AND wj.status IN (`+sqlPlaceholders(len(unsettled))+`)
			UNION
			SELECT wj.parent_session_id
			FROM worker_jobs wj
			LEFT JOIN worker_outcome_deliveries wod ON wod.worker_job_id = wj.id
			WHERE COALESCE(wj.parent_session_id, '') != ''
			  AND wj.status IN (`+sqlPlaceholders(len(settled))+`)
			  AND wod.worker_job_id IS NULL
			UNION
			SELECT wj.parent_session_id
			FROM worker_results wr
			JOIN worker_jobs wj ON wj.id = wr.worker_job_id
			LEFT JOIN worker_result_dispositions wrd ON wrd.result_id = wr.id
			WHERE COALESCE(wj.parent_session_id, '') != ''
			  AND wrd.accounted_at IS NULL
			UNION
			SELECT wj.parent_session_id
			FROM worker_decisions wd
			JOIN worker_jobs wj ON wj.id = wd.job_id
			WHERE COALESCE(wj.parent_session_id, '') != ''
			UNION
			SELECT wj.parent_session_id
			FROM worker_jobs wj
			WHERE COALESCE(wj.parent_session_id, '') != ''
			  AND wj.status = ?
			  AND wj.merge_status = ?
		)
		ORDER BY 1`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// VerifyIdleSettlement checks inside a single SQLite transaction that both the
// parent session's durable worker generation and the session's durable progress
// document version still match the observed values. A moved version returns
// ErrGenerationMismatch or ErrProgressVersionMismatch; any other error means
// the state could not be read.
func (s *Store) VerifyIdleSettlement(ctx context.Context, guard IdleSettlementGuard) error {
	if s == nil || s.DB == nil {
		return nil
	}
	if !guard.CheckWorkerGen && !guard.CheckProgressVersion {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if guard.CheckWorkerGen && strings.TrimSpace(guard.ParentSessionID) != "" {
		if err := verifyParentGenerationTx(ctx, tx, &ParentGenerationGuard{
			ParentSessionID: guard.ParentSessionID,
			Expected:        guard.ExpectedWorkerGen,
		}); err != nil {
			return err
		}
	}
	if guard.CheckProgressVersion && strings.TrimSpace(guard.ProgressSessionID) != "" {
		var current int64
		err := tx.QueryRowContext(ctx, `SELECT document_version FROM session_progress WHERE session_id = ?`,
			strings.TrimSpace(guard.ProgressSessionID)).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			current = 0
		}
		if current != guard.ExpectedProgressVersion {
			return ErrProgressVersionMismatch
		}
	}
	return nil
}

func (s *Store) Arm(ctx context.Context, lease Lease) (Lease, error) {
	return s.armWithGuard(ctx, lease, nil)
}

// ArmIfGeneration arms lease inside the SQLite writer transaction only if the
// parent session's durable worker generation still matches guard.Expected.
func (s *Store) ArmIfGeneration(ctx context.Context, lease Lease, guard ParentGenerationGuard) (Lease, error) {
	return s.armWithGuard(ctx, lease, &guard)
}

func (s *Store) armWithGuard(ctx context.Context, lease Lease, guard *ParentGenerationGuard) (Lease, error) {
	if s == nil || s.DB == nil {
		return Lease{}, fmt.Errorf("wait store is not configured")
	}
	lease.ID = uuid.NewString()
	lease.Status = "armed"
	lease.SessionID = strings.TrimSpace(lease.SessionID)
	lease.ProjectID = strings.TrimSpace(lease.ProjectID)
	lease.ProfileID = strings.TrimSpace(lease.ProfileID)
	lease.Deadline = lease.Deadline.UTC()
	conditions, err := json.Marshal(lease.Conditions)
	if err != nil {
		return Lease{}, err
	}
	loopbackPorts, err := json.Marshal(lease.LoopbackPorts)
	if err != nil {
		return Lease{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Lease{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyParentGenerationTx(ctx, tx, guard); err != nil {
		return Lease{}, err
	}
	if err := RetirePriorCoordinatorWakes(ctx, tx, lease, now); err != nil {
		return Lease{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE wait_leases SET status = 'canceled', reason = reason || ' (replaced by new wait)', updated_at = ?, resolved_at = ? WHERE session_id = ? AND status = 'armed'`, now, now, lease.SessionID); err != nil {
		return Lease{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO wait_leases
        (id, session_id, root_session_id, project_id, project_dir, tool_call_id, worker_job_id, profile_id, status, deadline_at, until_complete, conditions_json, loopback_ports_json, reason, created_at, updated_at)
	        VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, 'armed', ?, ?, ?, ?, ?, ?, ?)`,
		lease.ID, lease.SessionID, lease.RootSessionID, lease.ProjectID, lease.ProjectDir, lease.ToolCallID,
		lease.WorkerJobID, lease.ProfileID, waitDeadlineValue(lease.Deadline), lease.UntilComplete, string(conditions),
		string(loopbackPorts), lease.Reason, now, now); err != nil {
		return Lease{}, err
	}
	if err := tx.Commit(); err != nil {
		return Lease{}, err
	}
	return lease, nil
}

// KeepProgramResume replaces the program owner's record on an armed lease. A
// lease that has settled keeps what it had.
func (s *Store) KeepProgramResume(ctx context.Context, leaseID string, resume json.RawMessage) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("wait lease store is not configured")
	}
	record := string(resume)
	if record == "" {
		record = "null"
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE wait_leases SET conditions_json = json_set(conditions_json, '$[0].program_resume', json(?)), updated_at = ? WHERE id = ? AND status = 'armed' AND json_extract(conditions_json, '$[0].program_id') IS NOT NULL`,
		record, time.Now().UTC().Format(time.RFC3339Nano), leaseID)
	return err
}

// SettleLease resolves only the named lease.
func (s *Store) SettleLease(ctx context.Context, leaseID, status string, winner Condition) (bool, error) {
	return s.settleLeaseWithGuard(ctx, leaseID, status, winner, nil)
}

// SettleLeaseIfGeneration resolves the named lease inside the SQLite writer
// transaction only if the parent session's durable worker generation still
// matches guard.Expected.
func (s *Store) SettleLeaseIfGeneration(ctx context.Context, leaseID, status string, winner Condition, guard ParentGenerationGuard) (bool, error) {
	return s.settleLeaseWithGuard(ctx, leaseID, status, winner, &guard)
}

func (s *Store) settleLeaseWithGuard(ctx context.Context, leaseID, status string, winner Condition, guard *ParentGenerationGuard) (bool, error) {
	if s == nil || s.DB == nil {
		return false, nil
	}
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return false, fmt.Errorf("invalid wait lease settlement target")
	}
	switch status {
	case "resolved", "timed_out", "interrupted", "canceled":
	default:
		return false, fmt.Errorf("invalid wait terminal status %q", status)
	}
	winnerJSON := ""
	if winner.Kind != "" {
		encoded, err := json.Marshal(winner)
		if err != nil {
			return false, err
		}
		winnerJSON = string(encoded)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if guard == nil || strings.TrimSpace(guard.ParentSessionID) == "" {
		result, err := s.DB.ExecContext(ctx, `UPDATE wait_leases SET status = ?, winner_json = NULLIF(?, ''), updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
			status, winnerJSON, now, now, leaseID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n == 1, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyParentGenerationTx(ctx, tx, guard); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE wait_leases SET status = ?, winner_json = NULLIF(?, ''), updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
		status, winnerJSON, now, now, leaseID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return n == 1, nil
}

// SettleWorkerWait resolves the armed wait of a parked worker's job with
// winner, so the worker resumes with that outcome.
func (s *Store) SettleWorkerWait(ctx context.Context, workerJobID string, winner Condition) (bool, error) {
	if s == nil || s.DB == nil {
		return false, nil
	}
	encoded, err := json.Marshal(winner)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := s.DB.ExecContext(ctx, `UPDATE wait_leases SET status = 'resolved', winner_json = ?, updated_at = ?, resolved_at = ? WHERE worker_job_id = ? AND status = 'armed'`,
		string(encoded), now, now, strings.TrimSpace(workerJobID))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

const leaseColumns = `id, session_id, root_session_id, project_id, project_dir, tool_call_id,
	COALESCE(worker_job_id, ''), profile_id, status, deadline_at, until_complete, conditions_json, loopback_ports_json, reason`

type leaseRow interface{ Scan(dest ...any) error }

func scanLease(row leaseRow) (Lease, error) {
	var lease Lease
	var deadline sql.NullString
	var conditions, loopbackPorts string
	if err := row.Scan(&lease.ID, &lease.SessionID, &lease.RootSessionID, &lease.ProjectID, &lease.ProjectDir,
		&lease.ToolCallID, &lease.WorkerJobID, &lease.ProfileID, &lease.Status, &deadline, &lease.UntilComplete,
		&conditions, &loopbackPorts, &lease.Reason); err != nil {
		return Lease{}, err
	}
	var err error
	if lease.Deadline, err = parseWaitDeadline(deadline); err != nil {
		return Lease{}, err
	}
	if err := json.Unmarshal([]byte(conditions), &lease.Conditions); err != nil {
		return Lease{}, err
	}
	if err := json.Unmarshal([]byte(loopbackPorts), &lease.LoopbackPorts); err != nil {
		return Lease{}, err
	}
	return lease, nil
}

func (s *Store) Active(ctx context.Context) ([]Lease, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+leaseColumns+` FROM wait_leases WHERE status = 'armed' ORDER BY deadline_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Lease
	for rows.Next() {
		lease, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, lease)
	}
	return out, rows.Err()
}

func (s *Store) ForSession(ctx context.Context, sessionID string) (Lease, bool, error) {
	if s == nil || s.DB == nil {
		return Lease{}, false, nil
	}
	lease, err := scanLease(s.DB.QueryRowContext(ctx, `SELECT `+leaseColumns+` FROM wait_leases WHERE session_id = ? AND status = 'armed'`, strings.TrimSpace(sessionID)))
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, err
	}
	return lease, true, nil
}

// LatestResumeCandidate returns the latest completed or interrupted wait.
func (s *Store) LatestResumeCandidate(ctx context.Context, sessionID string) (Lease, bool, error) {
	return s.LatestResumeCandidateForOwner(ctx, sessionID, "")
}

// LatestResumeCandidateForOwner returns the latest completed or interrupted wait scoped to the caller.
func (s *Store) LatestResumeCandidateForOwner(ctx context.Context, sessionID, workerJobID string) (Lease, bool, error) {
	if s == nil || s.DB == nil {
		return Lease{}, false, nil
	}
	lease, err := scanLease(s.DB.QueryRowContext(ctx, `SELECT `+leaseColumns+resumeCandidateSQL, strings.TrimSpace(sessionID), strings.TrimSpace(workerJobID)))
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, err
	}
	return lease, true, nil
}

// PendingWorkerResume returns one undelivered settled worker wait.
func (s *Store) PendingWorkerResume(ctx context.Context, workerJobID string) (string, Condition, bool, error) {
	if s == nil || s.DB == nil {
		return "", Condition{}, false, nil
	}
	var leaseID string
	var winner string
	err := s.DB.QueryRowContext(ctx, pendingWorkerResumeSQL, strings.TrimSpace(workerJobID)).Scan(&leaseID, &winner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Condition{}, false, nil
	}
	if err != nil {
		return "", Condition{}, false, err
	}
	var condition Condition
	if err := json.Unmarshal([]byte(winner), &condition); err != nil {
		return "", Condition{}, false, err
	}
	return leaseID, condition, true, nil
}

// PendingAgentResumes returns undelivered settled coordinator waits.
func (s *Store) PendingAgentResumes(ctx context.Context) ([]Lease, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, pendingAgentResumesSQL)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Lease
	for rows.Next() {
		var lease Lease
		var winner string
		if err := rows.Scan(&lease.ID, &lease.SessionID, &lease.ProjectID, &winner); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(winner), &lease.Winner); err != nil {
			return nil, err
		}
		out = append(out, lease)
	}
	return out, rows.Err()
}

// MarkResumeDelivered records durable host receipt admission.
func (s *Store) MarkResumeDelivered(ctx context.Context, leaseID string) error {
	if s == nil || s.DB == nil || strings.TrimSpace(leaseID) == "" {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.DB.ExecContext(ctx, markResumeDeliveredSQL, now, now, strings.TrimSpace(leaseID))
	return err
}

// InterruptSession retires armed waits and undelivered coordinator results.
func (s *Store) InterruptSession(ctx context.Context, sessionID, status string) error {
	return s.RetireSession(ctx, sessionID, status, "session interruption")
}

// RetireSession records the local lifecycle event alongside the original wait reason.
func (s *Store) RetireSession(ctx context.Context, sessionID, status, cause string) error {
	if s == nil || s.DB == nil {
		return nil
	}
	if strings.TrimSpace(cause) == "" {
		return errors.New("wait retirement requires a cause")
	}
	if status != "interrupted" && status != "canceled" {
		return fmt.Errorf("invalid wait interruption status %q", status)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.DB.ExecContext(ctx, retireSessionWaitsSQL,
		status, cause, now, now, strings.TrimSpace(sessionID))
	return err
}

// A missing deadline is an explicit completion-only wait.
// RetirePriorCoordinatorWakes admits at most one pending wake for a coordinator
// lane. Worker leases keep their own pending wake.
func RetirePriorCoordinatorWakes(ctx context.Context, tx *sql.Tx, lease Lease, now string) error {
	if strings.TrimSpace(lease.WorkerJobID) != "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, retireUndeliveredWakesSQL, now, now, lease.SessionID)
	return err
}

func waitDeadlineValue(deadline time.Time) any {
	if deadline.IsZero() {
		return nil
	}
	return deadline.Format(time.RFC3339Nano)
}

func parseWaitDeadline(deadline sql.NullString) (time.Time, error) {
	if !deadline.Valid {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, deadline.String)
}

//go:embed retire_session_waits.sql
var retireSessionWaitsSQL string

//go:embed mark_resume_delivered.sql
var markResumeDeliveredSQL string

//go:embed pending_agent_resumes.sql
var pendingAgentResumesSQL string

//go:embed pending_worker_resume.sql
var pendingWorkerResumeSQL string

//go:embed resume_candidate.sql
var resumeCandidateSQL string

//go:embed retire_undelivered_wakes.sql
var retireUndeliveredWakesSQL string
