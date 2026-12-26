package inputs

import (
	"context"
	"errors"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/slash"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// promptEchoMessageID is the id for a submission's user row: the submission
// id itself, so clients reconcile their pending send by exact id match.
func promptEchoMessageID(submissionID string) string {
	if id := strings.TrimSpace(submissionID); id != "" {
		return id
	}
	return uuid.NewString()
}

// TrySlashPrompt starts or exits a workflow when text matches a slash command.
// submissionID is the prompt submission's operation id; the appended user row
// echoes it as its message id.
func (m *SlashCommands) TrySlashPrompt(ctx context.Context, sessionID, text, submissionID string) (*promptresult.Result, bool, error) {
	if m == nil {
		return nil, false, nil
	}
	trigger, ok := slash.ParseCommand(text)
	if !ok {
		return nil, false, nil
	}
	switch trigger {
	case "/exit", "/stop":
		return m.trySlashExit(ctx, sessionID, text, submissionID)
	}
	manifest, found := m.Resolver.Overlay.FindTriggerMatch(trigger)
	if !found {
		return nil, false, nil
	}
	if !manifest.Manifest.IsCatalogVisible() {
		return nil, true, workflowdef.ErrUnknownWorkflow
	}
	request := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), trigger))
	run, err := m.Starts.HumanText(ctx, sessionID, api.StartWorkflowRunRequest{
		WorkflowID:      manifest.Manifest.ID,
		WorkflowVersion: manifest.Manifest.Version,
		PresetID:        manifest.PresetID,
		OperationID:     promptEchoMessageID(submissionID),
		Request:         request,
	}, text)
	if err != nil {
		return nil, true, err
	}
	startID := strings.TrimSpace(run.StartMessageID)
	if startID == "" {
		return &promptresult.Result{MessageID: run.ID}, true, nil
	}
	return &promptresult.Result{
		MessageID: startID,
	}, true, nil
}

func (m *SlashCommands) trySlashExit(ctx context.Context, sessionID, text, submissionID string) (*promptresult.Result, bool, error) {
	run, err := m.exitTarget(ctx, sessionID, text, promptEchoMessageID(submissionID))
	if err != nil {
		return nil, true, err
	}
	if !run.Status.IsTerminal() {
		run, err = m.Controls.Exit(ctx, sessionID, run.ID, run.Revision, "user_exit")
		if err != nil {
			return nil, true, err
		}
	}
	endID := strings.TrimSpace(run.EndMessageID)
	if endID == "" {
		return &promptresult.Result{MessageID: run.ID}, true, nil
	}
	return &promptresult.Result{
		MessageID: endID,
	}, true, nil
}

// exitTarget returns the run an exit command is for. Its message records the
// run, so a command that a restart runs again never ends a later workflow.
func (m *SlashCommands) exitTarget(ctx context.Context, sessionID, text, messageID string) (*api.WorkflowRun, error) {
	stored, err := m.Transcript.TranscriptStore.GetMessage(ctx, sessionID, messageID)
	if err == nil {
		return m.Runs.Get(ctx, stored.WorkflowRunID)
	}
	if !errors.Is(err, store.ErrMessageNotFound) {
		return nil, err
	}
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if active == nil {
		return nil, runstate.ErrNoActiveRun
	}
	return active, m.Transcript.Append(ctx, sessionID, api.Message{
		ID:            messageID,
		Role:          api.MessageRoleUser,
		Content:       strings.TrimSpace(text),
		WorkflowRunID: active.ID,
		CreatedAt:     time.Now().UTC(),
	})
}

type SlashCommands struct {
	Runs       runstate.RunsRepository
	Resolver   *workflowcatalog.Resolver
	Starts     *lifecycle.Admission
	Controls   *lifecycle.Commands
	Transcript *publication.Messages
}
