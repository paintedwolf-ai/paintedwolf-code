package workeradmission

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskIdentity is a task call with the fields a planned leg supplies.
type TaskIdentity struct {
	MutationCapable bool
	AgentType       string
	Scope           api.TaskScope
	WorkflowWorkID  string
	Charter         api.WorkerTaskCharter
	Files           []string
	AfterWorkers    []string
	Name            string
	ReviewOf        string
	base            *api.WorkerTask
}

// TaskIdentityResolver reads the plan and result named by a task call.
type TaskIdentityResolver struct {
	WorkflowWork func(context.Context, string, string) (spawn.WorkflowWork, bool, error)
	Result       func(context.Context, workerrecords.Actor, string) (workerrecords.ResultRef, error)
	ReadTask     func(context.Context, string) (*api.WorkerTask, bool, error)
}

func (r TaskIdentityResolver) Resolve(ctx context.Context, sessionID string, args map[string]any) (TaskIdentity, error) {
	var id TaskIdentity
	id.AgentType, _ = args["agent_type"].(string)
	id.AgentType = strings.TrimSpace(id.AgentType)
	id.WorkflowWorkID, _ = args["workflow_work_id"].(string)
	id.WorkflowWorkID = strings.TrimSpace(id.WorkflowWorkID)
	_, scopeGiven := args["scope"]
	scope, err := api.TaskScopeFromArgs(args)
	if err != nil {
		return id, err
	}
	id.Scope = scope.Normalized()

	leg, planned, err := id.workflowWork(ctx, r, sessionID)
	if err != nil {
		return id, err
	}
	var charter *api.WorkerTaskCharter
	if planned {
		charter = leg.Charter
		if id.AgentType == "" {
			id.AgentType = leg.AgentType
		}
		if !scopeGiven && leg.Scope != nil {
			id.Scope = leg.Scope.Normalized()
		}
	}
	if id.AgentType == "" {
		return id, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{
				"reason": "missing_agent_type", "field": "agent_type",
				"missing_required_paths":  []string{"agent_type"},
				"workflow_allowed_agents": toolpolicy.StartableAgents(ctx),
			},
		}
	}
	capable, known := prompts.AgentMutationCapable(id.AgentType)
	if !known {
		return id, &toolrejection.ToolReject{Code: policycode.WorkerTypeUnavailable, Data: map[string]any{"agent_type": id.AgentType, "reason": "profile_unavailable", "workflow_allowed_agents": toolpolicy.StartableAgents(ctx)}}
	}
	id.MutationCapable = capable
	id.Charter, err = plannedTaskCharter(charter, args)
	if err != nil {
		return id, err
	}
	id.AfterWorkers, err = parseAfterWorkers(args)
	if err != nil {
		return id, err
	}
	id.Files, err = parseTaskFilesArg(args)
	if err != nil {
		return id, err
	}
	if len(id.Files) > 0 {
		if canOpen, known := prompts.AgentCanOpenFiles(id.AgentType); known && !canOpen {
			return id, &toolrejection.ToolReject{
				Code: policycode.ToolArgsInvalid,
				Data: map[string]any{
					"field":                   "files",
					"reason":                  "worker_cannot_open_files",
					"agent_type":              id.AgentType,
					"workflow_allowed_agents": fileOpeningAgents(ctx),
				},
			}
		}
	}
	id.Name, err = workerNameArg(args)
	if err != nil {
		return id, err
	}
	if raw, given := args["review_of"]; given {
		id.ReviewOf, _ = raw.(string)
		id.ReviewOf = strings.TrimSpace(id.ReviewOf)
		switch {
		case id.ReviewOf == "":
			return id, InvalidTaskArgument("review_of", "result_handle_required")
		case id.Scope.IsWrite():
			return id, InvalidTaskArgument("review_of", "review_requires_read_scope")
		case id.Scope.BaseOverlayID != "":
			return id, InvalidTaskArgument("review_of", "review_excludes_base_overlay_id")
		case len(id.AfterWorkers) != 0:
			return id, InvalidTaskArgument("review_of", "review_excludes_after_workers")
		case id.WorkflowWorkID != "":
			return id, InvalidTaskArgument("review_of", "review_excludes_workflow_work_id")
		}
	}
	id.base, err = r.stackedBase(ctx, sessionID, id.Scope.BaseOverlayID)
	if err != nil {
		return id, err
	}
	// Invalid arguments belong to the caller. Only the base's state belongs to the overlay policies.
	if _, reject := id.JobScope(sessionID); reject != nil && reject.Code == policycode.ToolArgsInvalid {
		return id, reject
	}
	return id, nil
}

// fileOpeningAgents lists the workers on this turn whose commands can open
// files. A reading worker excluded only for an empty project is still included
// because handing over files admits it.
func fileOpeningAgents(ctx context.Context) []string {
	roster := toolpolicy.AgentRosterFromContext(ctx)
	var candidates []string
	if roster != nil {
		excludedForAsk := make(map[string]bool, len(roster.Excluded))
		for _, ex := range roster.Excluded {
			if ex.Code == policycode.SessionAskModeActive {
				excludedForAsk[strings.ToLower(strings.TrimSpace(ex.Name))] = true
			}
		}
		for _, name := range roster.Declared {
			if _, unavail := roster.Unavailable(name); unavail {
				continue
			}
			if excludedForAsk[strings.ToLower(strings.TrimSpace(name))] {
				continue
			}
			candidates = append(candidates, name)
		}
	} else {
		candidates = spawn.AmbientAllowedAgents()
	}
	var out []string
	for _, name := range candidates {
		if canOpen, ok := prompts.AgentCanOpenFiles(name); ok && canOpen {
			out = append(out, name)
		}
	}
	return out
}

func (id *TaskIdentity) workflowWork(ctx context.Context, r TaskIdentityResolver, sessionID string) (spawn.WorkflowWork, bool, error) {
	if id.WorkflowWorkID == "" || r.WorkflowWork == nil {
		return spawn.WorkflowWork{}, false, nil
	}
	return r.WorkflowWork(ctx, sessionID, id.WorkflowWorkID)
}
