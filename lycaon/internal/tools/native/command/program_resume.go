package command

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// screenResume withholds a resume command that carries text the program's own
// output would have been screened for.
func (r *ProgramRuntime) screenResume(ctx context.Context, run *programRun, resume *commandprogram.Resume) *commandprogram.Resume {
	if resume == nil || resume.Command == "" {
		return resume
	}
	screening := run.capture.Screening
	screening.Policy = secretmatch.StreamPolicy{ManagedEchoes: true}
	text := resume.Command
	if resume.Cwd != "" {
		text += "\n" + resume.Cwd
	}
	screened, err := r.Projector.ScreenStream(ctx, run.capture.Scope, "capture.native", strings.NewReader(text), io.Discard, screening)
	if err != nil || screened.Redacted {
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapWithheld}
	}
	return resume
}

// storedResume is the record a parked program's lease keeps of how to continue
// it. Executions are how many the program had started: once it starts another,
// the plan no longer describes what is left.
type storedResume struct {
	Plan       commandprogram.ResumePlan `json:"plan"`
	Executions int64                     `json:"executions"`
}

// storedResume records how to continue a program held by state.
func (r *ProgramRuntime) storedResume(ctx context.Context, run *programRun, state commandprogram.WaitState) json.RawMessage {
	if state.Resume == nil {
		return nil
	}
	programID := run.root.Identity.ProgramID
	executions, err := r.Recorder.StartedProgramExecutions(ctx, programID)
	if err != nil {
		slog.WarnContext(ctx, "parked program keeps no resume command", "program_id", programID, "error", err)
		return nil
	}
	plan := state.Resume()
	if stated := r.screenResume(ctx, run, plan.At(r.clock().Now())); stated.Unavailable != "" {
		plan = commandprogram.ResumePlan{Unavailable: stated.Unavailable}
	}
	stored, err := json.Marshal(storedResume{Plan: plan, Executions: executions})
	if err != nil {
		slog.WarnContext(ctx, "parked program keeps no resume command", "program_id", programID, "error", err)
		return nil
	}
	return stored
}

// lostResume states a stored plan after a restart, which ends every job and
// keeps nothing of what the program did after the plan was made.
func (r *ProgramRuntime) lostResume(ctx context.Context, programID string, stored json.RawMessage) (*commandprogram.Resume, error) {
	if len(stored) == 0 || string(stored) == "null" {
		return nil, nil
	}
	var kept storedResume
	if err := json.Unmarshal(stored, &kept); err != nil {
		return nil, err
	}
	executions, err := r.Recorder.StartedProgramExecutions(ctx, programID)
	if err != nil {
		return nil, err
	}
	switch {
	case executions != kept.Executions:
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapProgress}, nil
	case kept.Plan.Jobs:
		return &commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}, nil
	}
	return kept.Plan.At(r.clock().Now()), nil
}
