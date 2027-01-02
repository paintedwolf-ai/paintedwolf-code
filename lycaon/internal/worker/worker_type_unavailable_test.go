package worker

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
)

func TestToolRejectFromErrorUnknownAgentListsStartableAgents(t *testing.T) {
	t.Parallel()

	ctx := toolpolicy.WithAgentRoster(context.Background(), &inject.AgentRoster{
		Effective: []string{"repo-researcher", "implementer"},
	})
	err := ToolRejectFromError(ctx, "instructions.insert", "w1", "missing-worker", workerops.ErrUnknownAgent)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.WorkerTypeUnavailable {
		t.Fatalf("err = %v, want WORKER_TYPE_UNAVAILABLE", err)
	}
	got, _ := reject.Data["workflow_allowed_agents"].([]string)
	want := []string{"repo-researcher", "implementer"}
	if !slices.Equal(got, want) {
		t.Fatalf("workflow_allowed_agents = %v, want %v", got, want)
	}
}
