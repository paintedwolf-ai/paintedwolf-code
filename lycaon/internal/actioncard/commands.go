package actioncard

import (
	"cmp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

// isCommandTool includes the retired tools whose stored results are programs.
func isCommandTool(tool string) bool { return toolcontract.ProgramResultProvenanceTool(tool) }

func init() {
	for _, name := range toolcontract.ContractNames() {
		if toolcontract.ProgramResultTool(name) {
			register(commandResult, name)
		}
	}
	register(commandResult, toolcontract.FamilyMembers(toolcontract.FamilyCommandJob)...)
}

// commandResult describes a command call with no program, such as one the
// host refused before parsing, and the output and stop calls on a job.
func commandResult(in ResultInput) Parts {
	result := in.Result
	parts := Parts{Noun: "command"}
	if command, ok := submittedCommand(result); ok {
		parts.Ran = command
	}
	if program := result.CommandProgram; program != nil {
		return programParts(parts, *program)
	}
	if result.Process != nil && result.Process.Handle != "" {
		parts.Opener = &api.ActionOpener{Kind: "running", ProcessHandle: result.Process.Handle}
	}
	return parts
}

// programParts describes a program that recorded no activities from its own state.
func programParts(parts Parts, program api.CommandProgramReceipt) Parts {
	switch program.State {
	case api.CommandProgramStateRunning, api.CommandProgramStateWaiting:
		// The program has no result yet.
	case api.CommandProgramStateCompleted:
		parts.Facts = append(parts.Facts, completedResultFact(program.StatusCode))
	case api.CommandProgramStateFailed:
		parts.Facts = append(parts.Facts, failedResultFact(program.StatusCode))
	case api.CommandProgramStateRejected:
		parts.Facts = append(parts.Facts, resultFact(api.ActionResultOutcomeRefused))
	case api.CommandProgramStateInterrupted:
		parts.Facts = append(parts.Facts, resultFact(api.ActionResultOutcomeInterrupted))
	}
	if program.StopCode != "" && program.State != api.CommandProgramStateCompleted {
		parts.Facts = append(parts.Facts, stoppedByFact("host_stop", program.StopCode))
	}
	if len(parts.Facts) > 0 {
		parts.Row = []api.ActionFactKind{api.ActionFactResult}
	}
	if took, ok := tookFact(program.StartedAt, program.SettledAt); ok {
		parts.Facts = append(parts.Facts, took)
	}
	return parts
}

// ForActivity describes one activity of a command program.
// commandMarks are the redaction marks on the submitted command argument.
func ForActivity(program api.CommandProgramReceipt, activity api.CommandActivity, result api.ToolResult, commandMarks []api.RedactedSpan) api.ActionDescriptor {
	label := strings.TrimSpace(activity.Label)
	if label == "" {
		label = toolpresentation.Label(result.Tool)
	}
	descriptor := api.ActionDescriptor{
		Label:     label,
		RowTarget: activity.ProcessTarget,
		Status:    activityStatus(activity.State),
		Ran:       commandRan(activityCommand(program, activity, result, len(commandMarks) > 0), result, commandMarks),
		Row:       []api.ActionFactKind{},
		Links:     activityLinks(program, activity, result),
	}
	var facts []api.ActionFact
	for _, fact := range result.CardFacts {
		if fact.Kind == api.ActionFactSourceObservation {
			facts = append(facts, fact)
		}
	}
	switch activity.State {
	case api.CommandActivityStateRunning, api.CommandActivityStateWaiting, api.CommandActivityStateUnknown:
		// No settled result is available.
	case api.CommandActivityStateCompleted:
		facts = append(facts, completedResultFact(activity.StatusCode))
		descriptor.Row = append(descriptor.Row, api.ActionFactResult)
	case api.CommandActivityStateFailed:
		facts = append(facts, failedResultFact(activity.StatusCode))
		descriptor.Row = append(descriptor.Row, api.ActionFactResult)
	case api.CommandActivityStateRefused:
		facts = append(facts, resultFact(api.ActionResultOutcomeRefused))
		if code := firstNonEmpty(program.StopCode, firstCode(result)); code != "" {
			facts = append(facts, stoppedByFact("host_stop", code))
		}
		descriptor.Row = append(descriptor.Row, api.ActionFactResult)
	case api.CommandActivityStateInterrupted:
		facts = append(facts, resultFact(api.ActionResultOutcomeInterrupted))
		descriptor.Row = append(descriptor.Row, api.ActionFactResult)
	}
	repeated := activity.ExecutionCount > 1 && activity.Repetitions > 1
	if activity.ExecutionCount > 1 {
		facts = append(facts, stepsFact(activity.ExecutionCount, activity.FailedCount, "executions"))
		if repeated {
			descriptor.Row = append(descriptor.Row, api.ActionFactSteps)
		}
	}
	// A program's timing is the activity's only when the activity is the whole program.
	// On a repeated activity, steps takes the second row slot and duration stays in facts.
	if len(program.Activities) == 1 {
		if took, ok := tookFact(program.StartedAt, program.SettledAt); ok {
			facts = append(facts, took)
			if !repeated {
				descriptor.Row = append(descriptor.Row, api.ActionFactTook)
			}
		}
	}
	if activity.JobHandle != "" {
		state := "finished"
		if activity.State.IsActive() {
			state = "running"
		}
		facts = append(facts, processFact(state))
		descriptor.Opener = &api.ActionOpener{Kind: "running", ProcessHandle: activity.JobHandle}
	}
	descriptor.Facts = ordered(facts)
	descriptor.Row = commandObservationRow(shownRow(descriptor.Row, descriptor.Facts), descriptor.Facts)
	if len(activity.ExecutionIDs) > 0 {
		descriptor.Preview = &api.ActionPreview{Kind: "output", Receipts: []api.ActionReceiptScope{{ProgramID: program.ID, ActivityID: activity.ID}}}
	}
	if descriptor.Opener == nil {
		descriptor.Opener = pathOpener(result.ToolArgs)
	}
	return descriptor
}

func commandObservationRow(row []api.ActionFactKind, facts []api.ActionFact) []api.ActionFactKind {
	for _, fact := range facts {
		if fact.Kind == api.ActionFactSourceObservation && len(fact.SourceCoverage) > 0 {
			if slices.Contains(row, fact.Kind) {
				return row
			}
			return append(row[:min(len(row), 1)], fact.Kind)
		}
	}
	return row
}

// commandRan carries the command's redaction marks when it shows the whole
// submitted command, re-addressed to the Ran text.
func commandRan(text string, result api.ToolResult, marks []api.RedactedSpan) api.ActionRan {
	ran := api.ActionRan{Text: text, Noun: "command"}
	if full, ok := submittedCommand(result); ok && full == text && len(marks) > 0 {
		ran.Redaction = &api.HostSecretRedactionMeta{Spans: retarget(marks, RanTextField)}
	}
	return ran
}

// RanTextField addresses redaction marks within a descriptor's Ran text.
const RanTextField = "ran.text"

func retarget(spans []api.RedactedSpan, field string) []api.RedactedSpan {
	out := make([]api.RedactedSpan, len(spans))
	for i, span := range spans {
		span.Field = field
		out[i] = span
	}
	return out
}

// activityStatus reads the state's declared groups. A state outside the
// vocabulary is shown as an error, never as done.
func activityStatus(state api.CommandActivityState) string {
	switch {
	case state.IsActive():
		return statusRunning
	case state.IsUnsuccessful(), !slices.Contains(api.AllCommandActivityStateValues(), state):
		return statusError
	}
	return statusDone
}

func completedResultFact(code *int) api.ActionFact {
	if code != nil && *code == 0 {
		return exitFact(api.ActionResultOutcomePassed, code)
	}
	return exitFact(api.ActionResultOutcomeCompleted, code)
}

func failedResultFact(code *int) api.ActionFact {
	if code != nil && *code != 0 {
		return exitFact(api.ActionResultOutcomeFailed, code)
	}
	return resultFact(api.ActionResultOutcomeFailed)
}

func rejectedOutcome(result api.ToolResult) api.ActionResultOutcome {
	if result.Outcome == api.ToolResultOutcomeRejected {
		return api.ActionResultOutcomeRefused
	}
	return api.ActionResultOutcomeFailed
}

func firstCode(result api.ToolResult) string {
	if len(result.Codes) > 0 {
		return result.Codes[0]
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// submittedCommand is the command a call ran: its command argument, or—for
// bound historical tool-and-command-form results only—the replayed form.
func submittedCommand(result api.ToolResult) (string, bool) {
	return submittedProgramCommand(api.CommandProgramReceipt{}, result)
}

func submittedProgramCommand(program api.CommandProgramReceipt, result api.ToolResult) (string, bool) {
	if command, ok := result.ToolArgs["command"].(string); ok && strings.TrimSpace(command) != "" {
		return command, true
	}
	if !historicalFormResultBound(program, result) {
		return "", false
	}
	return toolreach.FormCommand(result.Tool, result.ToolArgs)
}

func historicalFormResultBound(program api.CommandProgramReceipt, result api.ToolResult) bool {
	if !toolcontract.HistoricalCommandFormTool(result.Tool) {
		return false
	}
	if program.ID == "" && result.CommandProgram == nil {
		return false
	}
	parentID := program.ParentReceiptID
	if parentID == "" && result.CommandProgram != nil {
		parentID = result.CommandProgram.ParentReceiptID
	}
	if result.Invocation != nil {
		if result.Invocation.Tool != result.Tool {
			return false
		}
		if parentID != "" && result.Invocation.ID != "" && parentID != result.Invocation.ID {
			return false
		}
	}
	return true
}

// activityCommand is the text an activity ran. An activity of a compound
// command shows only its own statements, cut from the submitted source by
// the activity's byte spans.
func activityCommand(program api.CommandProgramReceipt, activity api.CommandActivity, result api.ToolResult, argsRedacted bool) string {
	full, ok := submittedProgramCommand(program, result)
	if !ok {
		return activity.Subject
	}
	if len(program.Activities) <= 1 {
		return full
	}
	// A replacement mark changes the text's length, so byte spans no longer line up.
	if argsRedacted {
		return activity.Subject
	}
	if slice := sliceSource(full, activity.Spans, program.SourceRef); slice != "" {
		return slice
	}
	return activity.Subject
}

// sliceSource joins the source text at spans on one source unit, merging
// overlapping spans and dropping repeats. Offsets are UTF-8 bytes.
func sliceSource(source string, spans []api.CommandActivitySpan, sourceRef string) string {
	type byteRange struct{ start, end int }
	var ranges []byteRange
	for _, span := range spans {
		if span.SourceRef != sourceRef || span.StartByte < 0 || span.StartByte >= span.EndByte || span.EndByte > len(source) {
			continue
		}
		ranges = append(ranges, byteRange{span.StartByte, span.EndByte})
	}
	slices.SortFunc(ranges, func(a, b byteRange) int { return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end)) })
	var merged []byteRange
	for _, r := range ranges {
		if last := len(merged) - 1; last >= 0 && r.start <= merged[last].end {
			merged[last].end = max(merged[last].end, r.end)
			continue
		}
		merged = append(merged, r)
	}
	var parts []string
	for _, r := range merged {
		text := strings.Trim(source[r.start:r.end], "\n")
		if !utf8.ValidString(text) || text == "" || (len(parts) > 0 && parts[len(parts)-1] == text) {
			continue
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n")
}

func activityLinks(program api.CommandProgramReceipt, activity api.CommandActivity, result api.ToolResult) []api.ActionLink {
	links := []api.ActionLink{inputLink(result.ToolArgsRef)}
	switch {
	case activity.JobHandle != "":
		links = append(links, api.ActionLink{Kind: linkOutput, ProcessHandle: activity.JobHandle})
	case result.ContentRef != nil || strings.TrimSpace(result.Content) != "":
		links = append(links, api.ActionLink{Kind: linkOutput, ContentRef: result.ContentRef})
	}
	if len(activity.ExecutionIDs) > 0 {
		links = append(links, api.ActionLink{Kind: linkReceipt, Receipts: []api.ActionReceiptScope{{ProgramID: program.ID, ActivityID: activity.ID}}})
	}
	return links
}
