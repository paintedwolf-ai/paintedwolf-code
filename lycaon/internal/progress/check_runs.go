package progress

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

// VerificationTask is the kind of a run of a check among all tasks.
const VerificationTask = "verification"

// RunStart says which call runs a program for a check. ProgramID is empty when
// the call was refused before it had a program.
type RunStart struct {
	ProgramID   string                         `json:"program,omitempty"`
	SessionID   string                         `json:"session"`
	ToolCallID  string                         `json:"tool_call"`
	ToolName    string                         `json:"tool,omitempty"`
	Disposition api.VerificationRunDisposition `json:"disposition"`
	DisplayName string                         `json:"display,omitempty"`
}

func (s RunStart) verificationID() string {
	return RunVerificationID(cmp.Or(s.ProgramID, s.ToolCallID))
}

// RunVerificationID is the task of the run that programID makes for a check.
func RunVerificationID(programID string) string { return VerificationTask + ":" + programID }

// RunEnd is what the host observed of a run as a whole, whether or not that can
// decide its check.
type RunEnd struct {
	Start RunStart `json:"-"`
	// TurnID is the turn the run belongs to, when that is not its check's.
	TurnID string `json:"turn,omitempty"`
	// Disposition is how the run relates to its check, when it started as
	// another one.
	Disposition      api.VerificationRunDisposition  `json:"disposition,omitempty"`
	ExecutionState   api.VerificationExecutionState  `json:"execution"`
	ObservedVerdict  api.VerificationObservedVerdict `json:"verdict,omitempty"`
	ExitCode         *int                            `json:"exit_code,omitempty"`
	SourceRevision   string                          `json:"source_revision,omitempty"`
	SourceRootDigest string                          `json:"source_root,omitempty"`
	DetailRef        string                          `json:"detail,omitempty"`
	RefusalCode      string                          `json:"refusal,omitempty"`
}

// Run is one run of a check. EndedAt is zero while its end is not recorded.
type Run struct {
	VerificationID string
	CheckID        uint64
	Objective      VerificationObjective
	DeclaredAt     time.Time
	// Start and End are nil for a check that no program ran.
	Start     *RunStart
	StartedAt time.Time
	End       *RunEnd
	EndedAt   time.Time
	// Attempt is nil when nothing that was observed can decide the check.
	Attempt *VerificationAttempt
	// InForce is the check's decision after the run.
	InForce VerificationDecision
}

// Disposition is how the run relates to its check, or "" when no program ran it.
func (r Run) Disposition() api.VerificationRunDisposition {
	switch {
	case r.End != nil && r.End.Disposition != "":
		return r.End.Disposition
	case r.Start != nil:
		return r.Start.Disposition
	}
	return ""
}

// RunsTx reads every run of the checks that a session declared, in the order in
// which they were first recorded.
func RunsTx(ctx context.Context, q db.DBTX, sessionID string) ([]Run, error) {
	ledger, err := readCheckLedger(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]Run, len(ledger.runs))
	for i, run := range ledger.runs {
		out[i] = *run
	}
	return out, nil
}

// StartRunTx records that a run for the session's check has started. Repeating
// it changes nothing.
func StartRunTx(ctx context.Context, tx *sql.Tx, sessionID string, check uint64, start RunStart, at time.Time) error {
	w, err := declaredCheckWriter(ctx, tx, sessionID, check)
	if err != nil {
		return err
	}
	id := start.verificationID()
	if err := w.append(ctx, questionledgers.EventInput{
		Kind: runStartedEvent, SourceRecordID: id, TaskID: id, CreatedAt: at,
	}, runStarted{Check: check, Run: start}); err != nil {
		return err
	}
	return questionledgers.RecordSessionsTaskStartedTx(ctx, tx, VerificationTask, id, sessionID)
}

// EndRunTx records the end of a run that observed nothing that can decide its
// check. The first end recorded of a run stands.
func EndRunTx(ctx context.Context, tx *sql.Tx, sessionID string, check uint64, end RunEnd) error {
	w, err := declaredCheckWriter(ctx, tx, sessionID, check)
	if err != nil {
		return err
	}
	id := end.Start.verificationID()
	if ended, err := runEndedTx(ctx, tx, id); err != nil || ended {
		return err
	}
	task, err := questionledgers.MapVerification(api.VerificationDecisionUnverified, end.ExecutionState == api.VerificationExecutionStateUnstarted)
	if err != nil {
		return err
	}
	return w.end(ctx, id, id, task, checkRecorded{Run: &end})
}

func declaredCheckWriter(ctx context.Context, tx *sql.Tx, sessionID string, number uint64) (checkWriter, error) {
	checks, err := ChecksTx(ctx, tx, sessionID)
	if err != nil {
		return checkWriter{}, err
	}
	if _, found := slices.BinarySearchFunc(checks, number, compareCheck); !found {
		return checkWriter{}, undeclaredCheck(number)
	}
	return checkWriter{tx: tx, session: sessionID, number: number}, nil
}

func runEndedTx(ctx context.Context, tx *sql.Tx, verificationID string) (bool, error) {
	session, err := questionledgers.SessionOfTaskEvent(ctx, tx, checkRecordedEvent, verificationID)
	return session != "", err
}

// end records the end of the run id and its place in the event sequence. key
// tells apart the ends recorded of one check.
func (w checkWriter) end(ctx context.Context, id, key string, task questionledgers.TaskMapping, body checkRecorded) error {
	if body.Run != nil {
		started, err := questionledgers.SessionOfTaskEvent(ctx, w.tx, runStartedEvent, id)
		if err != nil {
			return err
		}
		if started == "" {
			body.Start = &body.Run.Start
		}
	}
	// A run that was not recorded when it started begins with its end.
	if err := questionledgers.RecordSessionsTaskStartedTx(ctx, w.tx, VerificationTask, id, w.session); err != nil {
		return err
	}
	body.Check = w.number
	if err := w.append(ctx, questionledgers.EventInput{
		Kind: checkRecordedEvent, SourceRecordID: w.key() + "/" + key, TaskID: id,
		TaskOutcome: string(task.Outcome),
	}, body); err != nil {
		return err
	}
	return questionledgers.RecordSessionsTaskSettledTx(ctx, w.tx, VerificationTask, id, w.session)
}

// StartedRunSession returns the session whose check programID runs for, or "".
func StartedRunSession(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, programID string) (string, error) {
	return questionledgers.SessionOfTaskEvent(ctx, q, runStartedEvent, RunVerificationID(programID))
}
