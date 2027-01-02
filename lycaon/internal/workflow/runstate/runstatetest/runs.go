// Package runstatetest puts stored workflow runs into the state a test needs,
// through the same transactions the product commits.
package runstatetest

import (
	"context"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Start stores run as a newly started run, without replacing an active one.
func Start(ctx context.Context, runs *runstate.Repository, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	_, err := runs.Starts.ActivateStart(ctx, uuid.NewString(), "fixture", nil, run, runstate.StartMutation{
		ProjectDir: projectDir, Vars: vars,
	})
	return err
}

// Save commits the lifecycle fields of run and keeps its variables.
func Save(ctx context.Context, runs *runstate.Repository, run *api.WorkflowRun) error {
	return runs.Commands.CommitCommand(ctx, run, command())
}

// SaveVars commits the lifecycle fields of run together with vars.
func SaveVars(ctx context.Context, runs *runstate.Repository, run *api.WorkflowRun, projectDir string, vars map[string]any) error {
	mutation := command()
	mutation.ProjectDir, mutation.Vars = projectDir, vars
	if vars == nil {
		mutation.Vars = map[string]any{}
	}
	return runs.Commands.CommitCommand(ctx, run, mutation)
}

// Propose stores a workflow as the one proposed in the chat.
func Propose(ctx context.Context, scaffold runstate.ScaffoldRepository, sessionID, workflowID, version string) error {
	return scaffold.ChangeVars(ctx, sessionID, func(vars map[string]any) map[string]any {
		return runstate.SetWorkflowStartProposal(vars, workflowID, version, "")
	})
}

func command() runstate.CommandMutation {
	// A shared digest would make a second write a replay of the first.
	operation := uuid.NewString()
	return runstate.CommandMutation{OperationID: operation, Kind: "fixture", InputDigest: operation}
}
