package activitybriefing

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/briefing"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/prompts"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const (
	// receiptLimit and outputRunes bound what one change section reads.
	receiptLimit    = 16
	outputRunes     = 1024
	outputTotal     = 4096
	changeMaxTokens = 120
)

var changeTemplate = briefing.Template{ID: "activity_change", Version: "1"}

func buildSections(ctx context.Context, ev evidence) ([]briefing.SectionPlan, error) {
	choice := decide(ev.facts)
	purpose, err := purposeSection(ctx, ev)
	if err != nil {
		return nil, err
	}
	sections := []briefing.SectionPlan{purpose}
	switch choice.change {
	case changeGenerated:
		change, err := changeSection(ctx, ev)
		if err != nil {
			return nil, err
		}
		sections = append(sections, change)
	case changeNothingRan:
		sections = append(sections, nothingRanSection(ev))
	case changeNone:
	}
	return append(sections, outcomeSection(ev, choice)), nil
}

func purposeSection(ctx context.Context, ev evidence) (briefing.SectionPlan, error) {
	call := ev.cause.Call
	action := briefing.ActionEvidence{Action: briefing.ActionFacts{
		Tool: call.Name, CallRef: "tool_call:" + ev.target.ToolCallIds[0], Args: callArgs(call.Args), Session: ev.target.SessionID,
	}, PhaseScope: phaseScope(ev)}
	briefing.ApplyCause(&action, ev.cause)
	return briefing.PurposeSection(ctx, action)
}

func callArgs(raw string) map[string]any {
	if raw == "" {
		return nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return map[string]any{"arguments": raw}
	}
	return args
}

// phaseScope names the steps a card covers when it is part of its program or
// spans several calls; a card that is its whole invocation has none.
func phaseScope(ev evidence) string {
	var steps []string
	for _, activity := range ev.facts.activities {
		for _, step := range activity.Steps {
			steps = append(steps, step.Command)
		}
	}
	whole := !ev.partial && len(ev.target.ToolCallIds) <= 1
	if whole || len(steps) == 0 {
		return ""
	}
	return "steps: " + strings.Join(steps, "; ")
}

func changeSection(ctx context.Context, ev evidence) (briefing.SectionPlan, error) {
	vars := map[string]any{}
	var items []briefing.Item
	add := func(key string, role briefing.Role, kind, ref, text string, truncated bool, form wire.BriefingTextForm) {
		text = observability.RedactCaptureText(strings.TrimSpace(text))
		item := briefing.Item{Key: key, Role: role, SourceKind: kind, Ref: ref, TextForm: form, Audience: ev.target.SessionID}
		switch {
		case text == "":
			item.Inclusion, item.Reason = briefing.Unavailable, "absent"
		case truncated:
			item.Inclusion, item.Text = briefing.IncludedTruncated, text
			vars[key] = text
		default:
			item.Inclusion, item.Text = briefing.IncludedWhole, text
			vars[key] = text
		}
		items = append(items, item)
	}
	add("steps", briefing.RoleStructure, "activity_steps", "", formatSteps(ev.facts.activities), false, wire.BriefingTextFormProse)
	receipts, receiptsCut := formatReceipts(ev.executions)
	add("receipts", briefing.RoleObservation, "command_receipts", programRefs(ev.target), receipts, receiptsCut, wire.BriefingTextFormReceipts)
	output, outputCut := formatOutput(ev.executions)
	add("output", briefing.RoleObservation, "command_output", "", output, outputCut, wire.BriefingTextFormLiteral)
	if result := ev.cause.Call.Result; result != nil {
		add("call_result", briefing.RoleObservation, "tool_result", result.Ref, result.Outcome+": "+result.Content, len(result.Content) >= briefing.ResultReadChars, wire.BriefingTextFormCallResult)
	}
	system, err := prompts.RenderUtilityPrompt(ctx, guidance.UtilityActivityChangeSystemRef, nil)
	if err != nil {
		return briefing.SectionPlan{}, err
	}
	user, err := prompts.RenderUtilityPrompt(ctx, guidance.UtilityActivityChangeUserRef, vars)
	if err != nil {
		return briefing.SectionPlan{}, err
	}
	manifest := briefing.Manifest{ProfileID: ProfileID, ProfileVersion: profileVersion, SectionID: "change", Template: changeTemplate, Contract: briefing.TwoSentences, Items: items}.Sealed()
	return briefing.SectionPlan{ID: "change", Mode: briefing.Generated, Manifest: manifest, Prompt: briefing.Prompt{System: system, User: user, MaxTokens: changeMaxTokens}}, nil
}

func programRefs(target wire.ToolActivityBriefingTarget) string {
	refs := make([]string, 0, len(target.Members))
	for _, member := range target.Members {
		refs = append(refs, member.ProgramID+"/"+member.ActivityID)
	}
	return strings.Join(refs, ",")
}

func formatSteps(activities []wire.CommandActivity) string {
	var b strings.Builder
	for _, activity := range activities {
		for _, step := range activity.Steps {
			runs := "1 run"
			if step.Count != 1 {
				runs = fmt.Sprintf("%d runs", step.Count)
			}
			fmt.Fprintf(&b, "- %s: %s, %s\n", step.Command, step.State, runs)
		}
	}
	return b.String()
}

// receiptFacts are the receipt fields a change explanation may use.
type receiptFacts struct {
	Command           string `json:"command"`
	State             string `json:"state"`
	StatusCode        *int   `json:"status_code,omitempty"`
	StopCode          string `json:"stop_code,omitempty"`
	HostStopCode      string `json:"host_stop_code,omitempty"`
	EffectCertainty   string `json:"effect_certainty,omitempty"`
	AcceptedRevision  string `json:"accepted_revision,omitempty"`
	PublishedRevision string `json:"published_revision,omitempty"`
	RevisionConflict  bool   `json:"revision_conflict,omitempty"`
}

func formatReceipts(executions []wire.CommandExecutionReceipt) (string, bool) {
	var lines []string
	for _, execution := range executions[:min(len(executions), receiptLimit)] {
		raw, err := json.Marshal(receiptFacts{
			Command: execution.Command, State: string(execution.State), StatusCode: execution.StatusCode, StopCode: execution.StopCode,
			HostStopCode: execution.HostStopCode, EffectCertainty: execution.EffectCertainty, AcceptedRevision: execution.AcceptedRevision,
			PublishedRevision: execution.PublishedRevision, RevisionConflict: execution.RevisionConflict != nil,
		})
		if err == nil {
			lines = append(lines, string(raw))
		}
	}
	return strings.Join(lines, "\n"), len(executions) > receiptLimit
}

// formatOutput keeps each stream's last lines, which hold a settled
// command's result, within a per-stream and total bound.
func formatOutput(executions []wire.CommandExecutionReceipt) (string, bool) {
	var b strings.Builder
	cut := false
	for _, execution := range executions {
		for _, output := range execution.Outputs {
			text := output.TailPreview
			if text == "" {
				text = output.Preview
			}
			if text == "" {
				continue
			}
			runes := []rune(text)
			if len(runes) > outputRunes {
				text, cut = string(runes[len(runes)-outputRunes:]), true
			}
			cut = cut || output.PreviewTruncated
			entry := fmt.Sprintf("[%s %s]\n%s\n", execution.Command, output.Stream, text)
			if b.Len()+len(entry) > outputTotal {
				return b.String(), true
			}
			b.WriteString(entry)
		}
	}
	return b.String(), cut
}

// nothingRanText is the change of an activity the host refused before any
// step ran.
const nothingRanText = "Nothing ran."

func nothingRanSection(ev evidence) briefing.SectionPlan {
	items := []briefing.Item{
		{Key: "state", Role: briefing.RoleObservation, SourceKind: "activity_state", TextForm: wire.BriefingTextFormProse, Inclusion: briefing.IncludedWhole, Text: outcomeText(ev), Audience: ev.target.SessionID},
	}
	manifest := briefing.Manifest{ProfileID: ProfileID, ProfileVersion: profileVersion, SectionID: "change", Template: briefing.Template{ID: "activity_nothing_ran", Version: "1"},
		Contract: briefing.OneSentence, Items: items}.Sealed()
	return briefing.SectionPlan{ID: "change", Mode: briefing.Deterministic, Manifest: manifest, Text: nothingRanText}
}

func outcomeSection(ev evidence, choice decision) briefing.SectionPlan {
	text := outcomeText(ev)
	items := []briefing.Item{
		{Key: "policy", Role: briefing.RoleContext, SourceKind: "generation_policy", TextForm: wire.BriefingTextFormProse, Inclusion: briefing.IncludedWhole, Text: string(choice.row)},
		{Key: "state", Role: briefing.RoleObservation, SourceKind: "activity_state", TextForm: wire.BriefingTextFormProse, Inclusion: briefing.IncludedWhole, Text: text, Audience: ev.target.SessionID},
	}
	manifest := briefing.Manifest{ProfileID: ProfileID, ProfileVersion: profileVersion, SectionID: "outcome", Template: briefing.Template{ID: "activity_outcome", Version: "1"},
		Contract: briefing.OneSentence, Items: items}.Sealed()
	return briefing.SectionPlan{ID: "outcome", Mode: briefing.Deterministic, Manifest: manifest, Text: text}
}

// outcomeText states settled activity outcomes grouped by state and exit status,
// staying within briefing.OneSentence.MaxRunes.
func outcomeText(ev evidence) string {
	if !ev.facts.command {
		if result := ev.cause.Call.Result; result != nil && result.Outcome != "" {
			return "Result: " + result.Outcome
		}
		return "Running"
	}
	type outcomeKey struct {
		state   string
		hasExit bool
		exit    int
	}
	var order []outcomeKey
	counts := map[outcomeKey]int{}
	for _, activity := range ev.facts.activities {
		key := outcomeKey{state: string(activity.State)}
		if activity.StatusCode != nil {
			key.hasExit = true
			key.exit = *activity.StatusCode
		}
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	parts := make([]string, 0, len(order))
	for _, key := range order {
		count := counts[key]
		var part string
		if count == 1 {
			part = strings.ToUpper(key.state[:min(1, len(key.state))]) + key.state[min(1, len(key.state)):]
		} else {
			part = fmt.Sprintf("%d %s", count, key.state)
		}
		if key.hasExit {
			part += fmt.Sprintf(", exit %d", key.exit)
		}
		parts = append(parts, part)
	}
	joined := strings.Join(parts, "; ")
	if utf8.RuneCountInString(joined) <= briefing.OneSentence.MaxRunes {
		return joined
	}
	var kept []string
	used := 0
	for i, part := range parts {
		remaining := 0
		for _, k := range order[i:] {
			remaining += counts[k]
		}
		suffix := fmt.Sprintf("; +%d more", remaining)
		sep := 0
		if len(kept) > 0 {
			sep = 2
		}
		nextLen := used + sep + utf8.RuneCountInString(part)
		if nextLen+utf8.RuneCountInString(suffix) > briefing.OneSentence.MaxRunes && len(kept) > 0 {
			return strings.Join(kept, "; ") + suffix
		}
		kept = append(kept, part)
		used = nextLen
	}
	return strings.Join(kept, "; ")
}
