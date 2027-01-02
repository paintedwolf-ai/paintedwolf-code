package workerstate

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// NextRefusedCause qualifies a WorkerRoundNextRefused value when one wire code
// covers distinct host causes.
type NextRefusedCause string

const (
	NextRefusedCauseBlueprintNotFound         NextRefusedCause = "blueprint_not_found"
	NextRefusedCausePlanNotApproved           NextRefusedCause = "plan_not_approved"
	NextRefusedCauseImplementWorkflowNotReady NextRefusedCause = "implement_workflow_not_ready"

	NextRefusedCauseWorkflowPaused      NextRefusedCause = "paused"
	NextRefusedCauseWorkflowFinished    NextRefusedCause = "finished"
	NextRefusedCauseWorkflowUnavailable NextRefusedCause = "unavailable"
)

// NextRefusedDetail carries the structured host facts stored beside
// worker_rounds.next_refused so coordinator notices, person notices, and Den
// history all render the true cause and specific names from one source.
type NextRefusedDetail struct {
	Cause             NextRefusedCause `json:"cause,omitempty"`
	BlueprintPath     string           `json:"blueprint_path,omitempty"`
	WorkflowRunStatus string           `json:"workflow_run_status,omitempty"`
	OverlapWorker     string           `json:"overlap_worker,omitempty"`
	WaitingHandles    []string         `json:"waiting_handles,omitempty"`
	AgentType         string           `json:"agent_type,omitempty"`
	RecordsProfile    string           `json:"records_profile,omitempty"`
}

// IsZero reports whether d carries no structured detail.
func (d NextRefusedDetail) IsZero() bool {
	return d.Cause == "" &&
		d.BlueprintPath == "" &&
		d.WorkflowRunStatus == "" &&
		d.OverlapWorker == "" &&
		len(d.WaitingHandles) == 0 &&
		d.AgentType == "" &&
		d.RecordsProfile == ""
}

// Encode serializes d to a compact JSON object, or "" when empty.
func (d NextRefusedDetail) Encode() string {
	if d.IsZero() {
		return ""
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

// DecodeNextRefusedDetail parses a stored JSON detail column; empty input
// returns the zero value.
func DecodeNextRefusedDetail(raw string) NextRefusedDetail {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return NextRefusedDetail{}
	}
	var out NextRefusedDetail
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return NextRefusedDetail{}
	}
	return out
}

// NextRefusal pairs a closed WorkerRoundNextRefused code with its typed detail.
type NextRefusal struct {
	Reason api.WorkerRoundNextRefused
	Detail NextRefusedDetail
}

// IsZero reports whether no refusal occurred.
func (r NextRefusal) IsZero() bool { return r.Reason == "" }

// NextRefusedDetailFromReject extracts structured refusal facts from a typed
// tool rejection's Data map.
func NextRefusedDetailFromReject(reason api.WorkerRoundNextRefused, data map[string]any) NextRefusedDetail {
	if len(data) == 0 {
		return NextRefusedDetail{}
	}
	str := func(key string) string {
		v, _ := data[key].(string)
		return strings.TrimSpace(v)
	}
	switch reason {
	case api.WorkerRoundNextRefusedApprovalWithdrawn:
		var d NextRefusedDetail
		switch str("reason") {
		case string(NextRefusedCauseBlueprintNotFound):
			d.Cause = NextRefusedCauseBlueprintNotFound
		case string(NextRefusedCausePlanNotApproved):
			d.Cause = NextRefusedCausePlanNotApproved
		case string(NextRefusedCauseImplementWorkflowNotReady):
			d.Cause = NextRefusedCauseImplementWorkflowNotReady
		}
		d.BlueprintPath = str("blueprint_path")
		return d
	case api.WorkerRoundNextRefusedWorkflowStopped:
		status := str("workflow_run_status")
		var d NextRefusedDetail
		d.WorkflowRunStatus = status
		switch {
		case status == string(api.WorkflowRunStatusPaused) || status == string(api.WorkflowRunStatusPausedOnChild):
			d.Cause = NextRefusedCauseWorkflowPaused
		case api.WorkflowRunStatus(status).IsTerminal():
			d.Cause = NextRefusedCauseWorkflowFinished
		case status != "":
			d.Cause = NextRefusedCauseWorkflowUnavailable
		}
		return d
	case api.WorkerRoundNextRefusedWriteOverlap:
		return NextRefusedDetail{OverlapWorker: str("overlap_worker")}
	case api.WorkerRoundNextRefusedCoordinationProfileRequired:
		return NextRefusedDetail{
			AgentType:      str("agent_type"),
			RecordsProfile: str("records_profile"),
		}
	default:
		return NextRefusedDetail{}
	}
}

// NextRefusedCopy is the single source of rendered copy for a next-round
// refusal across the coordinator notice, the person's failure notice, and Den.
type NextRefusedCopy struct {
	Cause           string
	DenLabel        string
	CoordinatorStep string
	PersonAction    string
	CanInstruct     bool
	CanClose        bool
}

// DescribeNextRefused returns the true, specific copy for a next-round refusal
// and its recorded detail.
func DescribeNextRefused(reason api.WorkerRoundNextRefused, detail NextRefusedDetail) NextRefusedCopy {
	var out NextRefusedCopy
	switch reason {
	case api.WorkerRoundNextRefusedSpendLimit:
		out.Cause = "the session spend limit was reached"
		out.CoordinatorStep = "Ask the user to raise or clear the limit before continuing this worker."
		out.PersonAction = "Raise or clear the session spend limit in Settings, then instruct the worker to continue."

	case api.WorkerRoundNextRefusedWorkflowStopped:
		status := strings.TrimSpace(detail.WorkflowRunStatus)
		cause := detail.Cause
		if cause == "" && status != "" {
			switch {
			case status == string(api.WorkflowRunStatusPaused) || status == string(api.WorkflowRunStatusPausedOnChild):
				cause = NextRefusedCauseWorkflowPaused
			case api.WorkflowRunStatus(status).IsTerminal():
				cause = NextRefusedCauseWorkflowFinished
			default:
				cause = NextRefusedCauseWorkflowUnavailable
			}
		}
		switch cause {
		case NextRefusedCauseWorkflowPaused:
			if status == string(api.WorkflowRunStatusPausedOnChild) {
				out.Cause = "the workflow is waiting on a child workflow"
				out.CoordinatorStep = "Wait for the child workflow to finish before continuing this worker."
				out.PersonAction = "Wait for the child workflow to finish before continuing this worker."
			} else {
				out.Cause = "the workflow is paused"
				out.CoordinatorStep = "Resume the workflow before continuing this worker."
				out.PersonAction = "Resume the workflow, then instruct the worker to continue."
			}
		case NextRefusedCauseWorkflowFinished:
			if status != "" {
				out.Cause = fmt.Sprintf("the workflow has already ended (%s)", status)
			} else {
				out.Cause = "the workflow has already finished"
			}
			out.CoordinatorStep = "Start work outside the finished workflow instead of continuing this worker."
			out.PersonAction = "Start a new task outside the finished workflow instead of continuing this worker."
		case NextRefusedCauseWorkflowUnavailable:
			out.Cause = "the workflow run could not be read or loaded"
			out.CoordinatorStep = "Start work outside that workflow instead of continuing this worker."
			out.PersonAction = "Start a new task outside that workflow instead of continuing this worker."
		default:
			out.Cause = "the workflow is no longer running"
			out.CoordinatorStep = "Check the workflow state or start work outside it instead of continuing this worker."
			out.PersonAction = "Check the workflow state or start a new task outside it instead of continuing this worker."
		}

	case api.WorkerRoundNextRefusedApprovalWithdrawn:
		bp := strings.TrimSpace(detail.BlueprintPath)
		switch detail.Cause {
		case NextRefusedCauseBlueprintNotFound:
			if bp != "" {
				out.Cause = fmt.Sprintf("blueprint %s was not found", bp)
			} else {
				out.Cause = "the blueprint was not found"
			}
			out.CoordinatorStep = "Restore or update the blueprint path and obtain approval before continuing this worker."
			out.PersonAction = "Restore or update the blueprint and approve it before continuing this worker."
		case NextRefusedCausePlanNotApproved:
			if bp != "" {
				out.Cause = fmt.Sprintf("blueprint %s is not approved", bp)
			} else {
				out.Cause = "the blueprint is not approved"
			}
			out.CoordinatorStep = "Wait for blueprint approval before continuing this worker."
			out.PersonAction = "Review and approve the blueprint, then instruct the worker to continue."
		case NextRefusedCauseImplementWorkflowNotReady:
			if bp != "" {
				out.Cause = fmt.Sprintf("the implementation workflow for blueprint %s is not ready", bp)
			} else {
				out.Cause = "the implementation workflow for the blueprint is not ready"
			}
			out.CoordinatorStep = "Finish preparing the implementation workflow before continuing this worker."
			out.PersonAction = "Finish preparing the implementation workflow, then instruct the worker to continue."
		default:
			if bp != "" {
				out.Cause = fmt.Sprintf("blueprint %s approval is required", bp)
			} else {
				out.Cause = "blueprint approval is required"
			}
			out.CoordinatorStep = "Wait for blueprint approval before continuing this worker."
			out.PersonAction = "Review and approve the blueprint, then instruct the worker to continue."
		}

	case api.WorkerRoundNextRefusedResultsWaiting:
		handles := cleanHandles(detail.WaitingHandles)
		switch len(handles) {
		case 0:
			out.Cause = "earlier results are waiting to be settled"
		case 1:
			out.Cause = fmt.Sprintf("earlier result %s is waiting to be settled", handles[0])
		default:
			out.Cause = fmt.Sprintf("earlier results %s are waiting to be settled", strings.Join(handles, ", "))
		}
		out.CoordinatorStep = "Settle the waiting results first."
		out.PersonAction = "Review, land, or reject the worker's waiting results, then instruct the worker to continue."
		out.CanInstruct = true

	case api.WorkerRoundNextRefusedResultUnsealed:
		out.Cause = "the previous round's changes could not be sealed as a result"
		out.CoordinatorStep = "Inspect or resolve the unsealed workspace changes first."
		out.PersonAction = "Review the unsealed changes in the worker's workspace and resolve them before instructing the worker again."
		out.CanInstruct = true

	case api.WorkerRoundNextRefusedWriteOverlap:
		other := strings.TrimSpace(detail.OverlapWorker)
		if other != "" {
			out.Cause = fmt.Sprintf("write paths overlap with active worker %s", other)
			out.CoordinatorStep = fmt.Sprintf("Wait for %s to finish or resolve the overlapping write paths.", other)
			out.PersonAction = fmt.Sprintf("Wait for worker %s to finish or narrow the write paths, then instruct this worker again.", other)
		} else {
			out.Cause = "write paths overlap with another active worker"
			out.CoordinatorStep = "Wait for the overlapping worker to finish or resolve the overlapping write paths."
			out.PersonAction = "Wait for the overlapping worker to finish or narrow the write paths, then instruct this worker again."
		}
		out.CanInstruct = true

	case api.WorkerRoundNextRefusedCoordinationProfileRequired:
		agent := strings.TrimSpace(detail.AgentType)
		profile := strings.TrimSpace(detail.RecordsProfile)
		switch {
		case agent != "" && profile != "":
			out.Cause = fmt.Sprintf("agent %s uses tool profile %s, which does not allow worker coordination", agent, profile)
		case profile != "":
			out.Cause = fmt.Sprintf("tool profile %s does not allow worker coordination", profile)
		default:
			out.Cause = "this worker's tool profile does not allow worker coordination"
		}
		out.CoordinatorStep = "Switch to an agent whose tool profile allows worker coordination, or ask the user to update the profile before continuing."
		out.PersonAction = "Enable coordination access on the agent's tool profile in Settings, or use an agent whose profile allows worker coordination, then instruct the worker to continue."

	case api.WorkerRoundNextRefusedInstructionsUnreadable:
		out.Cause = "the worker's saved instructions are damaged and cannot be read"
		out.PersonAction = "Ask in chat to close this worker and give the work to a new one."
		out.CanClose = true
	}
	if out.Cause != "" {
		out.DenLabel = "No next round · " + out.Cause
	}
	return out
}

func cleanHandles(in []string) []string {
	out := make([]string, 0, len(in))
	for _, h := range in {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}
