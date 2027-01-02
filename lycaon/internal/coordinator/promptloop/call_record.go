package promptloop

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// toolCaptures is what an invocation left beside its content.
type toolCaptures struct {
	callRecord
	returnedOutput
}

// callRecord is what the call did. It stays true whatever becomes of the output.
type callRecord struct {
	programRefusal           *tools.ProgramRefusalVisibility
	programProgressPublished bool
	planItemCompleted        bool
	sourceContext            *api.SourceContext
	overlayPromotion         *api.OverlayPromotion
	ownerRef                 string
	fileEdits                []api.FileEditSnapshot
	fileEditsOmitted         int
	filesChanged             bool
	// changed names the files and databases the call changed, changedMore counts
	// the ones it does not name, and recordsWritten names the relations.
	changed         []string
	changedMore     int
	recordsWritten  []string
	recordNotices   []string
	externalAccess  *api.ExternalAccess
	process         *api.ToolProcessHandle
	verdict         *api.VerdictOutcome
	commandProgram  *api.CommandProgramReceipt
	pythonReceiptID string
	commandStarted  bool
	sourceRun       *tools.SourceRunCapture
	cardFacts       []api.ActionFact
	// operations names the row operations that the call carried out, one per row.
	operations []string
	// workerStarts are the workers that those rows gave a round.
	workerStarts []api.WorkerDispatch
	// notes are what those rows told the coordinator.
	notes        []api.CoordinatorNote
	workerReport *api.WorkerReportAcceptance
	completion   *api.ToolCompletion
	turnEffect   *tools.TurnEffect
}

// returnedOutput describes the content the call returned and goes with it.
type returnedOutput struct {
	visual           *tools.VisualCapture
	displaySubject   string
	skill            *api.SkillActivation
	sourceDeliveries []tools.SourceDeliveryTag
	shownEnds        []api.ShownEnd
	loss             api.ResultLoss
	listener         *api.LoopbackListenerFact
	// retrievedFrom is the handler-observed retrieval host.
	retrievedFrom string
	mcpEvidence   *evidence.MCPContent
	// sourceReads is the project text the handler returned.
	sourceReads []agentpresence.Read
}

func toolCapturesFrom(tc tools.ToolContext) toolCaptures {
	out := tc.Effects.Out
	if out == nil {
		return toolCaptures{}
	}
	record := callRecord{
		programRefusal:           out.ProgramRefusal,
		programProgressPublished: out.ProgramProgressPublished(),
		planItemCompleted:        out.PlanItemCompleted(),
		operations:               out.Operations(),
		workerStarts:             out.WorkerStarts(),
		notes:                    out.Notes(),
		sourceContext:            out.SourceContext,
		overlayPromotion:         out.OverlayPromotion,
		ownerRef:                 out.OwnerRef,
		fileEdits:                out.FileEdits,
		fileEditsOmitted:         out.OmittedEdits.Count,
		filesChanged:             out.FilesChanged(),
		externalAccess:           out.ExternalAccess,
		process:                  out.Process,
		verdict:                  out.Verdict,
		commandProgram:           out.CommandProgram,
		pythonReceiptID:          out.PythonReceiptID,
		commandStarted:           out.Command.Started,
		sourceRun:                out.SourceRun,
		cardFacts:                slices.Clone(out.CardFacts),
		workerReport:             out.WorkerReport,
		completion:               out.Completion,
		turnEffect:               out.TurnEffect,
		recordNotices:            append(guidance.RenderRowWrites(out.Facts.RowWrites), guidance.RenderRecordOutcomeNotices(out.Facts.RecordOutcomeNotices)...),
	}
	if unknown := guidance.RenderRecordOutcomeUnknown(out.Facts); unknown != "" {
		record.recordNotices = append(record.recordNotices, unknown)
	}
	record.changed, record.changedMore, record.recordsWritten = tc.ChangedNames()
	return toolCaptures{callRecord: record, returnedOutput: returnedOutput{
		visual:           out.Visual,
		displaySubject:   out.DisplaySubject,
		skill:            out.Skill,
		sourceDeliveries: slices.Clone(out.SourceDeliveries),
		shownEnds:        slices.Concat(out.ShownEnds, tools.FireEnds(out.ShownFires)),
		listener:         out.Listener,
		retrievedFrom:    out.Retrieval.Source,
		mcpEvidence:      out.Retrieval.MCP,
		sourceReads:      out.SourceReads,
	}}
}

// withoutText keeps the record's facts and drops text that files, output or a
// page supplied.
func (r callRecord) withoutText() callRecord {
	r.fileEditsOmitted += len(r.fileEdits)
	r.fileEdits, r.sourceContext = nil, nil
	if promotion := r.overlayPromotion; promotion != nil {
		r.overlayPromotion = &api.OverlayPromotion{FilesOmitted: promotion.FilesOmitted + len(promotion.Files)}
	}
	if r.commandProgram != nil {
		program := *r.commandProgram
		program.Outputs, program.MessageReads = nil, nil
		program.Activities = slices.Clone(program.Activities)
		for i := range program.Activities {
			program.Activities[i].Found, program.Activities[i].Action = nil, nil
		}
		r.commandProgram = &program
	}
	r.cardFacts = slices.Clone(r.cardFacts)
	for i := range r.cardFacts {
		r.cardFacts[i].Items, r.cardFacts[i].Caption = nil, ""
	}
	return r
}

// callRecordText states what the call did, for a result without its output.
func (l *toolInvocations) callRecordText(ctx context.Context, run toolInvocation) string {
	facts, stated := run.captures.textFacts()
	if !stated {
		return ""
	}
	facts["interrupted"] = run.interruption != nil
	text, err := guidance.RenderGuidance(ctx, "utility/call-record", facts)
	if err != nil {
		ownerFailureLog.Warn("what a call did could not be stated", "error", err)
		return ""
	}
	// Names have not crossed the screen that the output did.
	return l.Projection.projectToolResultForStorage(ctx, strings.TrimSpace(text), nil).content
}

// textFacts reports the template facts and whether there is anything to state.
func (r callRecord) textFacts() (map[string]any, bool) {
	names := slices.Clone(r.changed)
	edits := r.fileEdits
	if r.overlayPromotion != nil {
		edits = slices.Concat(edits, r.overlayPromotion.Files)
	}
	if len(names) == 0 {
		for i := range edits {
			if !slices.Contains(names, edits[i].Path) {
				names = append(names, edits[i].Path)
			}
		}
	}
	shown, more := guidance.ShownNames(names)
	more += r.changedMore
	facts := map[string]any{
		"changed": shown, "changed_more": more,
		"changed_unnamed": r.filesChanged && len(shown) == 0,
		"records":         r.recordsWritten, "notices": r.recordNotices,
		"step_done": r.planItemCompleted, "report_accepted": r.workerReport != nil,
		"running": "", "ended": "", "verdict": "", "operation": "", "state": "",
		"exited": false, "exit_status": 0,
	}
	stated := len(shown) > 0 || r.filesChanged || len(r.recordsWritten) > 0 || len(r.recordNotices) > 0 || r.planItemCompleted || r.workerReport != nil
	state := func(key, value string) {
		if value = strings.TrimSpace(value); value != "" {
			facts[key], stated = value, true
		}
	}
	if r.process != nil && r.process.Running {
		state("running", r.process.Handle)
	} else if r.process != nil {
		state("ended", r.process.Handle)
	}
	var jobs []string
	if program := r.commandProgram; program != nil {
		if program.StatusCode != nil {
			facts["exited"], facts["exit_status"], stated = true, *program.StatusCode, true
		}
		for i := range program.Activities {
			if job := program.Activities[i].JobHandle; job != "" && !slices.Contains(jobs, job) && (r.process == nil || r.process.Handle != job) {
				jobs, stated = append(jobs, job), true
			}
		}
	}
	facts["jobs"] = jobs
	if r.verdict != nil {
		state("verdict", r.verdict.Verdict)
	}
	if r.completion != nil && r.completion.State != "" {
		state("operation", r.completion.Operation)
		state("state", r.completion.State)
	}
	return facts, stated
}
