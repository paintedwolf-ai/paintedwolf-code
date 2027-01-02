// Package actioncard describes each visible action for Den's one action card.
// Descriptors are a pure function of the call, its result and its command
// activity: they read typed facts only, never output text, and are composed
// on read rather than stored.
package actioncard

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultInput is the host-projected input for describing a settled tool call.
type ResultInput struct {
	Result        api.ToolResult
	Marks         []api.RedactedSpan
	WorkerSummary *api.WorkerSummaryMeta
	CallOrigin    api.MessageOrigin
	// Label overrides the presentation catalog label lookup when non-empty.
	Label string
}

// Parts is what a tool family adds to the shared descriptor.
type Parts struct {
	Label     string
	RowTarget string
	Status    string
	Noun      string
	Ran       string
	Facts     []api.ActionFact
	Row       []api.ActionFactKind
	Preview   *api.ActionPreview
	// HostNote is what the host says about the result, apart from what the result says.
	HostNote string
	Opener   *api.ActionOpener
	FoldKey  string
	OmitTook bool
	// A successful observation of a session does not complete that session.
	RequireStatedResult bool
}

// presenter adds one family's facts, preview, opener and fold to the facts
// its handler stated and the facts every result carries in typed fields.
type presenter func(in ResultInput) Parts

var presenters = map[string]presenter{}

func register(p presenter, tools ...string) {
	for _, tool := range tools {
		presenters[tool] = p
	}
}

// labelFor is the card's name. Worker tools have none until the presentation
// catalog assigns one.
func labelFor(tool string) string {
	if label := toolpresentation.Label(tool); label != "" {
		return label
	}
	if ingestion.IsMCPToolName(tool) {
		return "Use MCP tool"
	}
	return ""
}

// ForCall describes a call before its result arrives. Command calls are
// described by their activities instead.
func ForCall(call api.ToolCall, argMarks ...api.RedactedSpan) *api.ActionDescriptor {
	call.Name = toolpresentation.PresentedName(call.Name)
	label := labelFor(call.Name)
	if label == "" || isCommandTool(call.Name) {
		return nil
	}
	if toolcontract.IsClass(call.Name, toolcontract.ClassPythonExecution) {
		label = PythonTitle(call.Args, len(argMarks) > 0)
	}
	rowTarget, ran, noun := "", "", nounFor(call.Name)
	if stated, ok := workerArgParts(call.Name, call.Args, ""); ok {
		rowTarget, ran, noun = stated.target, stated.ran, stated.noun
	}
	ran = firstNonEmpty(ran, strings.TrimSpace(call.DisplayTitle), toolpresentation.Title(call.Name, call.Args), call.Name)
	return &api.ActionDescriptor{
		Label:     label,
		RowTarget: rowTarget,
		Status:    statusRunning,
		Ran:       api.ActionRan{Text: ran, Noun: noun},
		Facts:     []api.ActionFact{},
		Row:       []api.ActionFactKind{},
		Links:     []api.ActionLink{inputLink(call.ArgsRef)},
	}
}

// ForResult describes a settled call whose card is not one of its program's
// activities: a call with no program, or a program that recorded none.
func ForResult(in ResultInput) *api.ActionDescriptor {
	in.Result.Tool = toolpresentation.PresentedName(in.Result.Tool)
	result := in.Result
	commandMarks := in.Marks
	label := cmp.Or(in.Label, labelFor(result.Tool))
	if label == "" && in.CallOrigin == api.MessageOriginHost && toolcontract.IsClass(result.Tool, toolcontract.ClassTaskDispatch) {
		label = "Worker finished"
	}
	if label == "" || (result.CommandProgram != nil && len(result.CommandProgram.Activities) > 0) {
		return nil
	}
	if toolcontract.IsClass(result.Tool, toolcontract.ClassPythonExecution) {
		label = PythonTitle(result.ToolArgs, len(commandMarks) > 0)
	}
	var parts Parts
	if describe, ok := presenters[result.Tool]; ok {
		parts = describe(in)
	} else if result.CommandProgram != nil {
		parts = commandResult(in)
	}
	if parts.Label != "" {
		label = parts.Label
	}
	facts := append(append(parts.Facts, result.CardFacts...), typedFacts(result)...)
	if parts.RequireStatedResult {
		status := resultStatus(result)
		settled := status == statusDone && (result.Outcome == "" || result.Outcome == api.ToolResultOutcomeCompleted) &&
			(result.Invocation == nil || result.Invocation.Status == api.InvocationStatusCompleted)
		if !settled {
			facts = slices.DeleteFunc(facts, func(f api.ActionFact) bool {
				return f.Kind == api.ActionFactResult && (status == statusError || f.Outcome == api.ActionResultOutcomeCompleted)
			})
		}
	}
	facts = append(facts, statusFacts(result, facts, parts.RequireStatedResult)...)
	if !parts.OmitTook {
		if took, ok := invocationTook(result.Invocation); ok {
			facts = append(facts, took)
		}
	}
	facts = ordered(facts)
	row := shownRow(parts.Row, facts)
	if len(row) == 0 {
		row = defaultRow(facts)
	}
	opener := cmp.Or(parts.Opener, fileOpener(result.FileEditPreviews), pathOpener(result.ToolArgs))
	ran := firstNonEmpty(parts.Ran, resultTarget(result), result.Tool)
	noun := firstNonEmpty(parts.Noun, nounFor(result.Tool))
	ranText := api.ActionRan{Text: ran, Noun: noun}
	if full, ok := submittedCommand(result); ok && full == ran && len(commandMarks) > 0 {
		ranText.Redaction = &api.HostSecretRedactionMeta{Spans: retarget(commandMarks, RanTextField)}
	}
	return &api.ActionDescriptor{
		Label:     label,
		RowTarget: parts.RowTarget,
		Status:    cmp.Or(parts.Status, descriptorStatus(result)),
		Ran:       ranText,
		Facts:     facts,
		Row:       commandObservationRow(row, facts),
		Preview:   parts.Preview,
		HostNote:  parts.HostNote,
		Links:     resultLinks(result),
		Opener:    opener,
		FoldKey:   parts.FoldKey,
	}
}

const (
	statusRunning = "running"
	statusDone    = "done"
	statusError   = "error"
)

// descriptorStatus follows a program's own state when the result carries one.
func descriptorStatus(result api.ToolResult) string {
	if program := result.CommandProgram; program != nil {
		return programStatus(program.State)
	}
	return resultStatus(result)
}

// programStatus reads the program state's declared groups. A state outside
// the vocabulary is shown as an error, never as done.
func programStatus(state api.CommandProgramState) string {
	switch {
	case state.IsActive():
		return statusRunning
	case state.IsUnsuccessful(), !slices.Contains(api.AllCommandProgramStateValues(), state):
		return statusError
	}
	return statusDone
}

func resultStatus(result api.ToolResult) string {
	if result.Outcome.IsUnsuccessful() {
		return statusError
	}
	if invocation := result.Invocation; invocation != nil {
		switch invocation.Status {
		case api.InvocationStatusRunning:
			return statusRunning
		case api.InvocationStatusRejected, api.InvocationStatusError, api.InvocationStatusInterrupted:
			return statusError
		case api.InvocationStatusCompleted:
		}
	}
	if result.Process != nil && result.Process.Running {
		return statusRunning
	}
	return statusDone
}

// resultTarget is the host's screened readable target for a result.
func resultTarget(result api.ToolResult) string {
	if subject := strings.TrimSpace(result.DisplaySubject); subject != "" {
		return subject
	}
	if title := strings.TrimSpace(result.DisplayTitle); title != "" {
		return title
	}
	return toolpresentation.Title(result.Tool, result.ToolArgs)
}

func inputLink(ref *api.ChatContentReference) api.ActionLink {
	return api.ActionLink{Kind: linkInput, ContentRef: ref}
}

const (
	linkInput   = "input"
	linkOutput  = "output"
	linkReceipt = "receipt"
)

func resultLinks(result api.ToolResult) []api.ActionLink {
	links := []api.ActionLink{inputLink(result.ToolArgsRef)}
	switch {
	case result.Process != nil && result.Process.Handle != "":
		links = append(links, api.ActionLink{Kind: linkOutput, ProcessHandle: result.Process.Handle})
	case result.ContentRef != nil || strings.TrimSpace(result.Content) != "":
		links = append(links, api.ActionLink{Kind: linkOutput, ContentRef: result.ContentRef})
	}
	if program := result.CommandProgram; program != nil {
		links = append(links, api.ActionLink{Kind: linkReceipt, Receipts: []api.ActionReceiptScope{{ProgramID: program.ID}}})
	} else if receiptID := strings.TrimSpace(result.PythonReceiptID); receiptID != "" {
		links = append(links, api.ActionLink{Kind: linkReceipt, Receipts: []api.ActionReceiptScope{{ProgramID: receiptID}}})
	}
	return links
}
