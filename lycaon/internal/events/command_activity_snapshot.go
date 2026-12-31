package events

import (
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/pkg/api"
)

// describeActivityProgram attaches each running command activity's card. A
// progress event carries no arguments, so activities show their subjects.
func describeActivityProgram(ev api.ActivityEvent) api.ActivityEvent {
	if ev.Progress == nil || ev.Progress.CommandProgram == nil {
		return ev
	}
	progress := *ev.Progress
	program := cloneCommandActivityProgram(progress.CommandProgram)
	call := api.ToolResult{Tool: ev.ToolName, ToolCallID: ev.ToolCallID}
	for i := range program.Activities {
		action := actioncard.ForActivity(*program, program.Activities[i], call, nil)
		program.Activities[i].Action = &action
	}
	progress.CommandProgram = program
	ev.Progress = &progress
	return ev
}

func cloneCommandActivityProgram(input *api.CommandProgramReceipt) *api.CommandProgramReceipt {
	if input == nil {
		return nil
	}
	result := *input
	result.Activities = slices.Clone(input.Activities)
	for i := range result.Activities {
		activity := &result.Activities[i]
		activity.ExecutionIDs = slices.Clone(activity.ExecutionIDs)
		activity.Spans = slices.Clone(activity.Spans)
		activity.Steps = slices.Clone(activity.Steps)
		activity.StatusCode = cloneActivityStatus(activity.StatusCode)
		if activity.Action != nil {
			action := *activity.Action
			action.Facts = cloneActionFacts(activity.Action.Facts)
			action.Row = slices.Clone(activity.Action.Row)
			action.Links = cloneActionLinks(activity.Action.Links)
			if activity.Action.Preview != nil {
				preview := *activity.Action.Preview
				preview.Lines = slices.Clone(activity.Action.Preview.Lines)
				preview.Receipts = slices.Clone(activity.Action.Preview.Receipts)
				action.Preview = &preview
			}
			if activity.Action.Opener != nil {
				opener := *activity.Action.Opener
				opener.Line = cloneActivityStatus(activity.Action.Opener.Line)
				action.Opener = &opener
			}
			activity.Action = &action
		}
	}
	result.Outputs = slices.Clone(input.Outputs)
	for i := range result.Outputs {
		if result.Outputs[i].Limit != nil {
			limit := *result.Outputs[i].Limit
			result.Outputs[i].Limit = &limit
		}
	}
	result.StatusCode = cloneActivityStatus(input.StatusCode)
	return &result
}

func cloneActionFacts(input []api.ActionFact) []api.ActionFact {
	out := slices.Clone(input)
	for i := range out {
		fact := &out[i]
		if fact.SourceCoverage != nil {
			cov := slices.Clone(fact.SourceCoverage)
			for j := range cov {
				cov[j].Boundaries = slices.Clone(cov[j].Boundaries)
			}
			fact.SourceCoverage = cov
		}
		fact.SourceWindows = slices.Clone(fact.SourceWindows)
		fact.ExitCode = cloneActivityStatus(fact.ExitCode)
		fact.HTTPStatus = cloneActivityStatus(fact.HTTPStatus)
		fact.Items = slices.Clone(fact.Items)
		fact.Sequence = slices.Clone(fact.Sequence)
		fact.DecidedAt = cloneActivityTime(fact.DecidedAt)
		fact.Hosts = slices.Clone(fact.Hosts)
		fact.Port = cloneActivityStatus(fact.Port)
	}
	return out
}

func cloneActionLinks(input []api.ActionLink) []api.ActionLink {
	out := slices.Clone(input)
	for i := range out {
		link := &out[i]
		if link.ContentRef != nil {
			ref := *link.ContentRef
			ref.PreviewRows = slices.Clone(link.ContentRef.PreviewRows)
			link.ContentRef = &ref
		}
		link.Receipts = slices.Clone(link.Receipts)
	}
	return out
}

func cloneActivityStatus(input *int) *int {
	if input == nil {
		return nil
	}
	result := *input
	return &result
}

func cloneActivityTime(input *time.Time) *time.Time {
	if input == nil {
		return nil
	}
	result := *input
	return &result
}
