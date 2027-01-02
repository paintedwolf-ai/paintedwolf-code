package invocation

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/pkg/api"
)

type activityInput struct {
	receipt          api.CommandExecutionReceipt
	operation, scope string
	arguments        map[string]any
	span             api.CommandActivitySpan
	pipeline         bool
	// step names an operation on one of the host's databases, and found counts
	// what it read.
	step  *activityRule
	found *api.ActionFact
}

func activityOutcome(state api.CommandActivityState, status *int) string {
	if status != nil && (state == api.CommandActivityStateCompleted || (state == api.CommandActivityStateFailed && *status != 0)) {
		return fmt.Sprintf("Exited %d", *status)
	}
	return activityStateOutcome(state)
}

const preparingActivityOutcome = "Preparing"

func failedActivityOutcome(activity api.CommandActivity) string {
	if activity.FailedCount == 1 && activity.Repetitions == 1 {
		for _, step := range activity.Steps {
			if step.ID == activity.ID && step.Failed == 1 {
				return step.Outcome
			}
		}
	}
	if activity.FailedCount < activity.ExecutionCount {
		return fmt.Sprintf("Finished · %d steps reported failure", activity.FailedCount)
	}
	return activityStateOutcome(api.CommandActivityStateFailed)
}

func readProgramActivities(ctx context.Context, tx *sql.Tx, program api.CommandProgramReceipt, display func(string) string) ([]api.CommandActivity, error) {
	return readProgramActivitiesWith(ctx, tx, program, display, loadActivityDeclarations)
}

func readProgramActivitiesWith(
	ctx context.Context,
	tx *sql.Tx,
	program api.CommandProgramReceipt,
	display func(string) string,
	loadDeclarations func() (activityDeclarations, error),
) ([]api.CommandActivity, error) {
	declared, err := loadDeclarations()
	if err != nil {
		return nil, fmt.Errorf("load activity declarations: %w", err)
	}
	groups, err := readActivityGroups(ctx, tx, program.ID, declared, display)
	if err != nil {
		return nil, err
	}
	state := activityProgramSettled
	if program.State.IsActive() {
		state = activityProgramRunning
	} else if program.State == api.CommandProgramStateCompleted && program.StatusCode != nil && *program.StatusCode == 0 {
		state = activityProgramSucceeded
	}
	activities := composeActivityGroupsWith(declared, groups, state)
	if len(activities) == 0 && state != activityProgramRunning {
		state := program.State.SettledActivityState()
		if state == api.CommandActivityStateCompleted && program.StatusCode != nil && *program.StatusCode != 0 {
			state = api.CommandActivityStateFailed
		}
		outcome := activityOutcome(state, program.StatusCode)
		fallback := ruleOf(declared.defaults[nativemanifest.ActivityDefaultRun])
		activities = []api.CommandActivity{{ID: program.ID, Group: fallback.group, HeadlineTier: fallback.headlineTier, Phase: fallback.phase, Label: fallback.label, Subject: program.StopCode, State: state, Outcome: outcome, StatusCode: program.StatusCode, ExecutionIDs: []string{}, Spans: []api.CommandActivitySpan{}, Steps: []api.CommandActivityStep{}}}
	}
	return activities, nil
}

// admittedProgramExecution excludes execution rows that only record preparation or refusal.
//
//go:embed admitted_program_execution.sql
var admittedProgramExecution string

// ActivitySummary reads complete counts without paging execution bodies.
func (r *SQLRecorder) ActivitySummary(ctx context.Context, session, program string) (api.CommandProgramReceipt, error) {
	return r.activitySummary(ctx, session, program, false)
}

// LiveActivitySummary returns an empty receipt until the program reaches an operation.
func (r *SQLRecorder) LiveActivitySummary(ctx context.Context, session, program string) (api.CommandProgramReceipt, error) {
	return r.activitySummary(ctx, session, program, true)
}

func (r *SQLRecorder) activitySummary(ctx context.Context, session, program string, live bool) (api.CommandProgramReceipt, error) {
	display := r.pathDisplay(ctx, session)
	tx, err := r.beginProgramRead(ctx)
	if err != nil {
		return api.CommandProgramReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := readProgram(ctx, tx, session, program)
	if err != nil {
		return result, err
	}
	if live {
		var admitted bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM invocation_program_executions WHERE program_id=? AND `+admittedProgramExecution+`)`, program).Scan(&admitted)
		if err != nil || !admitted {
			return api.CommandProgramReceipt{}, err
		}
	}
	result.Activities, err = readProgramActivities(ctx, tx, result, display)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

type activityObserverKey struct{}

// ActivityObserver receives committed changes to a program's activities.
type ActivityObserver struct {
	Execution func(ctx context.Context, program, execution string)
	Settled   func(ctx context.Context, program string)
}

// WithActivityObserver binds live presentation to this invocation's lifetime.
// A program that outlives its call still reports through it until it settles.
func WithActivityObserver(ctx context.Context, observer ActivityObserver) context.Context {
	return context.WithValue(ctx, activityObserverKey{}, observer)
}

func notifyActivity(ctx context.Context, program, execution string) {
	if observer, ok := ctx.Value(activityObserverKey{}).(ActivityObserver); ok && observer.Execution != nil {
		observer.Execution(ctx, program, execution)
	}
}

func notifySettled(ctx context.Context, program string) {
	if observer, ok := ctx.Value(activityObserverKey{}).(ActivityObserver); ok && observer.Settled != nil {
		observer.Settled(ctx, program)
	}
}
