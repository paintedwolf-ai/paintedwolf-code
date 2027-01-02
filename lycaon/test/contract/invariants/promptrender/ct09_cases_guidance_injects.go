package promptrender

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/interactions"
)

// viewContextCases renders inject.RenderViewContextBlock over each view part
// present or absent.
func viewContextCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	knobs := []casegen.Knob{
		indexKnob("editors", []string{"editors"}, []string{"", "one"}),
		indexKnob("worker_files", []string{"worker_files"}, []string{"", "one"}),
		indexKnob("diffs", []string{"diffs"}, []string{"", "one"}),
		indexKnob("folder", []string{"folder", "folder_worker"}, []string{"", "project", "worker"}),
		indexKnob("search", []string{"search_query", "search_hit"}, []string{"", "query", "hit"}),
		indexKnob("findings", []string{"findings"}, []string{"", "one"}),
	}
	return []guidanceCase{{
		unit: "guidance/view-context", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			var view api.ViewContext
			if knobValue[int](knobs, set, "editors") == 1 {
				view.Editors = []api.ViewEditor{{DisplayPath: "a.go", Selection: &api.ViewSelection{StartLine: 2, EndLine: 4}}}
			}
			if knobValue[int](knobs, set, "worker_files") == 1 {
				view.WorkerFiles = []api.ViewWorkerFile{{WorkerName: "worker-1", DisplayPath: "a.go", Selection: &api.ViewSelection{StartLine: 2, EndLine: 4}}}
			}
			if knobValue[int](knobs, set, "diffs") == 1 {
				view.Diffs = []api.ViewPath{{DisplayPath: "a.go"}}
			}
			switch knobValue[int](knobs, set, "folder") {
			case 1:
				view.Folder = &api.ViewPath{DisplayPath: "src/"}
			case 2:
				view.Folder = &api.ViewPath{DisplayPath: "src/", WorkerName: "worker-1"}
			}
			switch knobValue[int](knobs, set, "search") {
			case 1:
				view.Search = &api.ViewSearch{Query: "main"}
			case 2:
				view.Search = &api.ViewSearch{Query: "main", Hit: &api.ViewLocation{Path: "src/main.go", DisplayPath: "src/main.go", Line: 3}}
			}
			if knobValue[int](knobs, set, "findings") == 1 {
				view.Findings = []api.ViewFinding{{RuleID: "R1", Level: api.FindingLevel("high")}}
			}
			return e.unscopedRender(inject.RenderViewContextBlock(ctx, e.inj, "sess-view", view)), nil
		},
	}}, nil
}

// workerCharterCases renders inject.RenderWorkerCharter over each charter
// section present or absent and with or without a coordinator supplement.
func workerCharterCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	knobs := []casegen.Knob{
		indexKnob("known_facts", []string{"part.known_facts"}, []string{"none", "two"}),
		indexKnob("constraints", []string{"part.constraints"}, []string{"none", "two"}),
		indexKnob("done_when", []string{"part.done_when"}, []string{"none", "two"}),
		indexKnob("context_refs", []string{"part.context_refs"}, []string{"none", "two"}),
		indexKnob("shared_context", []string{"part.shared_context"}, []string{"none", "set"}),
		indexKnob("supplement", []string{"part.supplement"}, []string{"none", "set"}),
	}
	return []guidanceCase{{
		unit: "guidance/worker-charter", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			charter := api.WorkerTaskCharter{Goal: "Fix the parser."}
			if knobValue[int](knobs, set, "known_facts") == 1 {
				charter.KnownFacts = []string{"Fact A", "Fact B"}
			}
			if knobValue[int](knobs, set, "constraints") == 1 {
				charter.Constraints = []string{"Stay in scope", "Keep public API"}
			}
			if knobValue[int](knobs, set, "done_when") == 1 {
				charter.DoneWhen = []string{"Tests pass", "Diff reviewed"}
			}
			if knobValue[int](knobs, set, "context_refs") == 1 {
				charter.ContextRefs = []string{"parser.go", "lexer.go"}
			}
			if knobValue[int](knobs, set, "shared_context") == 1 {
				charter.SharedContext = "Shared interface contract."
			}
			if knobValue[int](knobs, set, "supplement") == 1 {
				charter.Supplement = &api.WorkerTaskCharter{
					Goal:       "Focus on edge cases.",
					KnownFacts: []string{"Empty input panics"},
					DoneWhen:   []string{"Empty input returns error"},
				}
			}
			text, err := inject.RenderWorkerCharter(ctx, e.inj, charter)
			if err != nil {
				return guidanceRender{}, err
			}
			return e.unscopedRender(text), nil
		},
	}}, nil
}

// workerRoundCases renders inject.RenderWorkerRoundBlock over hoststate.WorkerStates
// and the Cartesian product of started_by, brief, instructions, workspace/prior
// state, and results_ahead / unhandled_results bounds.
func workerRoundCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := workerRepsBy(e.wReps, func(workerRep) bool { return true },
		func(wr workerRep) string { return wr.ws.AgentID })
	startedByValues := []api.WorkerRoundStartedBy{
		api.WorkerRoundStartedByDispatch,
		api.WorkerRoundStartedByInstruction,
		api.WorkerRoundStartedByContinuation,
	}
	startedLabels := make([]string, len(startedByValues))
	for i, s := range startedByValues {
		startedLabels[i] = string(s)
	}
	rounds := []struct {
		label, workspace, prior string
		startRejected           bool
	}{
		{"first", "", "", false},
		{"first-start-rejected", "", "", true},
		{"retained", "retained", "", false},
		{"retained-open", "retained", "open", false},
		{"retained-open-start-rejected", "retained", "open", true},
		{"retained-shelved", "retained", "shelved", false},
		{"retained-landed", "retained", "landed", false},
		{"refreshed", "refreshed", "landed", false},
		{"refreshed-undone", "refreshed", "undone", false},
		{"refreshed-start-rejected", "refreshed", "landed", true},
		{"reset", "reset", "rejected", false},
		{"reset-start-rejected", "reset", "rejected", true},
		{"restarted", "restarted", "", false},
		{"restarted-start-rejected", "restarted", "", true},
	}
	roundLabels := make([]string, len(rounds))
	for i, r := range rounds {
		roundLabels[i] = r.label
	}
	bounds := []struct {
		label            string
		resultsAhead     int64
		unhandledResults int64
	}{
		{"zero-at-limit", 0, 0},
		{"default-none", workerrecords.DefaultResultsAhead, 0},
		{"default-one", workerrecords.DefaultResultsAhead, 1},
		{"default-below", workerrecords.DefaultResultsAhead, 3},
		{"default-at-limit", workerrecords.DefaultResultsAhead, workerrecords.DefaultResultsAhead},
		{"high-below", 20, 5},
	}
	boundLabels := make([]string, len(bounds))
	for i, b := range bounds {
		boundLabels[i] = b.label
	}
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].ws.ID }),
		indexKnob("started_by", []string{"started_by"}, startedLabels),
		indexKnob("brief", []string{"has_brief", "brief_done_in"}, []string{"brief", "none", "completed"}),
		indexKnob("instructions", []string{"instruction_count"}, []string{"two", "none"}),
		indexKnob("omitted", []string{"instructions_omitted"}, []string{"zero", "two"}),
		indexKnob("round", []string{"round", "workspace", "prior_change", "start_rejected", "earlier_results"}, roundLabels),
		indexKnob("bounds", []string{"results_ahead", "unhandled_results", "next_result_reaches_limit"}, boundLabels),
		indexKnob("carried_subscriptions", []string{"carried_subscriptions"}, []string{"none", "one", "two"}),
	}
	return []guidanceCase{{
		unit: "guidance/worker-round", recipient: interactions.RecipientWorker, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			wr := reps[knobValue[int](knobs, set, "rep")]
			r := rounds[knobValue[int](knobs, set, "round")]
			b := bounds[knobValue[int](knobs, set, "bounds")]
			frame := inject.WorkerRoundFrame{
				Ordinal:          1,
				StartedBy:        string(startedByValues[knobValue[int](knobs, set, "started_by")]),
				Workspace:        r.workspace,
				PriorChange:      r.prior,
				StartRejected:    r.startRejected,
				ResultsAhead:     b.resultsAhead,
				UnhandledResults: b.unhandledResults,
			}
			if r.workspace != "" {
				frame.Ordinal, frame.EarlierResults = 2, []string{"res-1"}
			}
			if knobValue[int](knobs, set, "brief") == 0 {
				frame.Charter = api.WorkerTaskCharter{Goal: "Fix the parser."}
			}
			// A completed brief belongs to a later round that was told something else.
			completed := knobValue[int](knobs, set, "brief") == 2
			if completed {
				frame.Charter = api.WorkerTaskCharter{Goal: "Fix the parser."}
				frame.Ordinal, frame.BriefDoneIn = 2, 1
			}
			if completed || knobValue[int](knobs, set, "instructions") == 0 {
				frame.Instructions = []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Start with tests."}, {Worker: "coordinator", Seq: 2, Body: "Keep the API."}}
			}
			if knobValue[int](knobs, set, "omitted") == 1 {
				frame.InstructionsOmitted = 2
			}
			switch knobValue[int](knobs, set, "carried_subscriptions") {
			case 1:
				frame.CarriedSubscriptions = []string{"watch-1"}
			case 2:
				frame.CarriedSubscriptions = []string{"watch-1", "watch-2"}
			}
			block, err := inject.RenderWorkerRoundBlock(ctx, e.inj, "sess-round", frame)
			if err != nil {
				return guidanceRender{}, err
			}
			return workerRender(block.Header, wr), nil
		},
	}}, nil
}

// workerContinuationCases renders worker.RenderWorkerContinuationEntry over
// hoststate.WorkerStates and settlement-admitted started_by values.
func workerContinuationCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := workerRepsBy(e.wReps, func(workerRep) bool { return true },
		func(wr workerRep) string { return wr.ws.AgentID })
	startedByValues := []api.WorkerRoundStartedBy{
		api.WorkerRoundStartedByContinuation,
		api.WorkerRoundStartedByInstruction,
	}
	startedByLabels := make([]string, len(startedByValues))
	for i, v := range startedByValues {
		startedByLabels[i] = string(v)
	}
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].ws.ID }),
		indexKnob("started_by", []string{"started_by"}, startedByLabels),
	}
	return []guidanceCase{{
		unit: "guidance/worker-continuation", recipient: interactions.RecipientWorker, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			wr := reps[knobValue[int](knobs, set, "rep")]
			startedBy := startedByValues[knobValue[int](knobs, set, "started_by")]
			text, err := worker.RenderWorkerContinuationEntry(ctx, e.inj, wr.auth.Reader, "wsess-cont", startedBy)
			if err != nil {
				return guidanceRender{}, err
			}
			return workerRender(text, wr), nil
		},
	}}, nil
}

// scanListStub serves the session's scans to the guidance provider.
type scanListStub struct {
	scan.ScanCoordinator
	scans []api.CodeScan
}

func (s scanListStub) ListBySessionID(context.Context, string) ([]api.CodeScan, error) {
	return s.scans, nil
}

// scanFinishedCases queue the scan-finished notice with the envelope
// coordinatorcontrol.Owed makes for every way a scan ends, and render it on
// stock coordinators through RenderPendingNudge.
func scanFinishedCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(coordRep) bool { return true },
		func(cr coordRep) string {
			return fmt.Sprint(cr.auth.Reader.Facts()["can_read"])
		})
	statuses := api.CodeScanStatusTerminalValues()
	names := make([]string, len(statuses))
	for i, status := range statuses {
		names[i] = string(status)
	}
	coverage := api.AllScanCoverageStatusValues()
	covered := make([]string, len(coverage))
	for i, status := range coverage {
		covered[i] = string(status)
	}
	running := [][]string{nil, {"scan-2"}, {"scan-2", "scan-3"}}
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("status", []string{"scan_status", "scan_complete"}, names),
		indexKnob("coverage", []string{"scan_partial"}, covered),
		indexKnob("found", []string{"scan_findings_count"}, []string{"none", "some"}),
		indexKnob("compared", []string{"scan_compared", "scan_new_count", "scan_new_critical_count"}, []string{"no", "nothing_new", "new", "new_critical"}),
		indexKnob("resolved", []string{"scan_resolved_count"}, []string{"none", "some"}),
		indexKnob("running", []string{"scans_running"}, []string{"none", "one", "two"}),
	}
	return []guidanceCase{{
		unit: "guidance/coordinator-scan-finished", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			finished := api.CodeScan{
				ID: "scan-1", Categories: []api.ScanCategory{api.ScanCategorySecurity},
				Status: statuses[knobValue[int](knobs, set, "status")], CoverageStatus: coverage[knobValue[int](knobs, set, "coverage")],
				FindingsCount: 4 * knobValue[int](knobs, set, "found"),
			}
			owed := &coordinatorcontrol.Owed{
				CompareScan: func(context.Context, string) (*coordinatorcontrol.ScanComparison, error) {
					compared := knobValue[int](knobs, set, "compared")
					// A scan that did not cover everything has no comparison.
					if compared == 0 || !finished.CoverageStatus.IsEstablishesAbsence() {
						return nil, nil
					}
					out := &coordinatorcontrol.ScanComparison{Resolved: knobValue[int](knobs, set, "resolved")}
					if finished.FindingsCount > 0 && compared > 1 {
						out.New, out.NewCritical = 3, compared-2
					}
					return out, nil
				},
				RunningScans: func(context.Context, string) ([]string, error) {
					return running[knobValue[int](knobs, set, "running")], nil
				},
			}
			engine := &kick.KickEngine{}
			engine.SetPromptEngine(e.s.Engine())
			engine.QueueDeferred("sess-scan", "coordinator-scan-finished", owed.ScanFinishedEnvelope(ctx, "sess-scan", finished).KickOptions()...)
			engine.TakePendingKickIDUnless("sess-scan", nil)
			text, _, _, err := engine.RenderPendingNudge(ctx, "sess-scan", kick.CoordinatorKickRenderContext{Reader: cr.auth.Reader})
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}}, nil
}

// scanGuidanceCases renders scan guidance through scan.GuidanceProvider from
// a completed security scan's guidance rows.
func scanGuidanceCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	knobs := []casegen.Knob{
		{Name: "count", Facts: []string{"item.count"}, Values: []any{3, 1}},
		indexKnob("fix", []string{"item.fix"}, []string{"fix", "none"}),
	}
	return []guidanceCase{{
		unit: "guidance/scan-guidance-ephemeral", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			row := api.ScanGuidanceSummary{Code: "R1", Message: "Untrusted input reaches a query.", Count: knobValue[int](knobs, set, "count")}
			if knobValue[int](knobs, set, "fix") == 0 {
				row.Fix = "Validate input."
			}
			p := scan.NewGuidanceProvider(scanListStub{scans: []api.CodeScan{{
				Status: api.CodeScanStatusComplete, Categories: []api.ScanCategory{api.ScanCategorySecurity},
				Guidance: []api.ScanGuidanceSummary{row}, CreatedAt: e.now,
			}}}, scancfg.DefaultAgentBudget())
			p.SetInjectRenderer(e.inj)
			msgs := p.Prepend(ctx, "sess-scan", nil)
			if len(msgs) == 0 {
				return guidanceRender{}, nil
			}
			return e.unscopedRender(msgs[0].Content), nil
		},
	}}, nil
}

// rejectCases renders the reject template through its two producers: the
// stock hint catalog through guidance.StaticRejectFormatter, one code per
// distinct effect, informational category and banner emit, and frozen OAR
// copy through guidance.RenderPolicyCopy for each effect that renders copy.
// Neither producer has a recipient, so the renders carry no authority to check.
func rejectCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	hints, err := guidance.LoadHintConfigStock()
	if err != nil {
		return nil, err
	}
	codes := make([]string, 0, len(hints.HintCodes))
	for code := range hints.HintCodes {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	var labels []string
	seen := map[string]bool{}
	for _, code := range codes {
		h := hints.HintCodes[code]
		key := fmt.Sprintf("%s|%t|%t", strings.TrimSpace(h.Effect), strings.TrimSpace(h.Category) == "informational", strings.TrimSpace(h.Emit) == guidance.EmitBanner)
		if !seen[key] {
			seen[key] = true
			labels = append(labels, "hint:"+code)
		}
	}
	// Copy-rendering OAR effects with a shipped rule of each.
	for _, oar := range []string{"block:APPROVAL_RULE_DENIED", "warn:SANDBOX_TRY_READ_PATH", "nudge:AMBIENT_GROUNDING_ESCALATED"} {
		labels = append(labels, "oar:"+oar)
	}
	// The baseline is a program that ran: effects and left-out statements
	// render only beside its counts.
	knobs := []casegen.Knob{
		indexKnob("rep", []string{casegen.AnyFact}, labels),
		{Name: "command_state", Facts: []string{"execution", "execution.not_started", "execution.active", "execution.observed"}, Values: []any{"observed", "active", "not_started", ""}},
		{Name: "command_effects", Facts: []string{"execution.has_effects"}, Values: []any{1, 0}},
		{Name: "command_unstarted", Facts: []string{"execution.unstarted_first", "execution.unstarted_more"}, Values: []any{0, 1, 3}},
	}
	formatter := guidance.NewStaticRejectFormatter(hints)
	return []guidanceCase{{
		unit: "guidance/reject/_reject.md", recipient: unscopedRecipient, knobs: knobs,
		needsUnscopedRecorder: true,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			label := labels[knobValue[int](knobs, set, "rep")]
			if code, ok := strings.CutPrefix(label, "hint:"); ok {
				text, err := formatter.Format(ctx, code, map[string]any{})
				if err != nil {
					return guidanceRender{}, err
				}
				return guidanceRender{text: text, recipientless: true}, nil
			}
			effect, code, _ := strings.Cut(strings.TrimPrefix(label, "oar:"), ":")
			var details map[string]any
			if state := knobValue[string](knobs, set, "command_state"); state != "" {
				started, completed := 1, knobValue[int](knobs, set, "command_effects")
				if state == "not_started" {
					started, completed = 0, 0
				}
				details = map[string]any{
					"tool": "command", "command_execution": state, "program_executed_children": started,
					"program_completed_effects": completed, "program_uncertain_effects": 0,
				}
				if unstarted := knobValue[int](knobs, set, "command_unstarted"); unstarted > 0 {
					details["program_unstarted"], details["program_unstarted_first"] = unstarted, "git push origin main"
				}
			}
			text, err := guidance.RenderPolicyCopy(ctx, code, effect, map[string]string{"what": "The call was refused.", "cause": "A rule matched.", "fix": "Adjust the call."}, details)
			if err != nil {
				return guidanceRender{}, err
			}
			return guidanceRender{text: text, recipientless: true}, nil
		},
	}}, nil
}

// continuationRecordCases renders the continuation record as compaction
// renders it: the delivered references and summary levels, whose
// through_ord covers every compacted source, and the session revision digest,
// which renders the summary level with no ordinal. Its reader has the session
// records or not.
func continuationRecordCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	var records *hoststate.TurnAuthority
	for i, cr := range e.cReps {
		if cr.auth.Reader.Mints()["read"] && cr.auth.Reach.RecordsDatabase(recordrelations.Messages) != "" {
			records = &e.cReps[i].auth
			break
		}
	}
	if records == nil {
		return nil, fmt.Errorf("no coordinator with the session records")
	}
	knobs := []casegen.Knob{
		repKnob([]string{"session_records"}, 2, func(i int) string { return []string{"records", "none"}[i] }),
		indexKnob("record", []string{"through_ord"}, []string{"summary", "references", "revision"}),
		indexKnob("source", []string{"s.handles", "s.tool"}, []string{"message", "handles", "message-without-tool"}),
	}
	return []guidanceCase{{
		unit: "guidance/compaction/continuation-record", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			reach, auth := records.Reach, *records
			if knobValue[int](knobs, set, "rep") == 1 {
				reach, auth = toolreach.Offered(nil), e.zeroAuth()
			}
			source := map[string]any{"tool": "command", "handles": []string(nil), "message_id": "m-3"}
			switch knobValue[int](knobs, set, "source") {
			case 1:
				handle := "read#1"
				if mints := auth.Reader.Mints(); mints["web"] && !mints["read"] {
					handle = "web#1"
				}
				source = map[string]any{"tool": "command", "handles": []string{handle}, "message_id": "m-1"}
			case 2:
				source = map[string]any{"tool": "", "handles": []string(nil), "message_id": "m-4"}
			}
			data := map[string]any{"level": "summary", "through_ord": 12, "summary_through_ord": 8, "unsummarized_from_ord": 9, "unsummarized_through_ord": 12, "facts": []string{"Fact A"}, "compacted_sources": []map[string]any{source}, "sources_omitted": 2}
			switch knobValue[int](knobs, set, "record") {
			case 1:
				data = map[string]any{"level": "references", "through_ord": 12, "compacted_sources": []map[string]any{source}, "sources_omitted": 2}
			case 2:
				data = map[string]any{"level": "", "facts": []string{"revision"}, "compacted_sources": []map[string]any{source}}
			}
			text, err := e.gr.RenderWithReach(ctx, reach, "compaction/continuation-record", data)
			if err != nil {
				return guidanceRender{}, err
			}
			return guidanceRender{text: text, auth: auth, backticks: true}, nil
		},
	}}, nil
}

// sourceChangesCases renders inject.RenderSourceChangesBlock over briefs
// sourcebrief builds: a git move or a checkout from a detached head, files
// another actor changed, files seen changing while the chat's commands ran, and
// either overflow class, with the record read or not.
func sourceChangesCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps,
		func(cr coordRep) bool { return cr.state.RootCount > 0 },
		func(cr coordRep) string {
			return ""
		})
	if len(reps) == 0 {
		return nil, fmt.Errorf("no stock coordinator with folders")
	}
	knobs := []casegen.Knob{
		indexKnob("git", []string{"git", "g.from_ref", "g.from_ref != g.to_ref"}, []string{"move", "detached", "none"}),
		indexKnob("files", []string{"files"}, []string{"one", "none"}),
		indexKnob("command_files", []string{"command_files", "files or git"}, []string{"none", "one", "several changes"}),
		// An overflow alone makes a block, so the lists can all be empty.
		indexKnob("overflow", []string{"truncated", "own_truncated"}, []string{"foreign", "none", "own", "both"}),
		indexKnob("unread", []string{"unread", "files or command_files or git"}, []string{"none", "part or all"}),
	}
	return []guidanceCase{{
		unit: "guidance/source-changes", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[0]
			var brief inject.SourceChangeBrief
			switch knobValue[int](knobs, set, "git") {
			case 0:
				brief.Git = []inject.SourceGitLine{{Kind: "checkout", FromRef: "main", ToRef: "feat", FromCommit: "111", ToCommit: "222", At: "14:00 UTC"}}
			case 1:
				brief.Git = []inject.SourceGitLine{{Kind: "checkout", ToRef: "feat", ToCommit: "222", At: "14:00 UTC"}}
			}
			if knobValue[int](knobs, set, "files") == 0 {
				brief.Files = []inject.SourceChangeFile{{Path: "a.go", Actor: "user", Op: "modify", At: "14:01 UTC", Effects: 1}}
			}
			if changes := knobValue[int](knobs, set, "command_files"); changes > 0 {
				brief.Files = append(brief.Files, inject.SourceChangeFile{Path: "gen.go", Actor: "external", Op: "create", At: "14:01 UTC", Effects: changes, DuringYourCommand: true})
			}
			ov := knobValue[int](knobs, set, "overflow")
			brief.Truncated, brief.OwnTruncated = ov == 0 || ov == 3, ov == 2 || ov == 3
			brief.Unread = knobValue[int](knobs, set, "unread") == 1
			return coordinatorRender(inject.RenderSourceChangesBlock(ctx, e.inj, cr.auth.Reader, "sess-sc", brief), cr), nil
		},
	}}, nil
}

// JobActionKey tells readers apart by what the ledger lets them do with a job.
func JobActionKey(auth hoststate.TurnAuthority) string {
	return fmt.Sprintf("output=%t end=%t refusals=%t stop=%t",
		auth.Reader.CanQueryTable("output"), auth.Reader.CanQueryTable("process_details"),
		auth.Reader.CanQueryTable("sandbox_refusals"), auth.Reader.Facts()["token_session_owned_process_control"] == true)
}

// commandJobsCases renders inject.RenderCommandJobsBlock for each ledger
// shape: running and exited rows. A coordinator's authority is projected with the live resources, which
// promote the resources' control tools.
func commandJobsCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	shapes := []string{"running", "background", "exited", "exited-refused", "exited-uncounted"}
	jobsFor := func(shape string) []bgprocess.JobSnapshot {
		running := bgprocess.JobSnapshot{Handle: "cmd-run", Mode: bgprocess.JobModeAwaited, OriginTool: "command", StartedAt: e.now.Add(-30 * time.Second), Timeout: 2 * time.Minute, Stages: []hostcmd.StageResult{{Command: "go test ./..."}}}
		exited := bgprocess.JobSnapshot{Handle: "cmd-exit", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: e.now.Add(-2 * time.Minute), Exited: true, ExitCode: 1, Refusals: new(0)}
		switch shape {
		case "background":
			running.Mode = bgprocess.JobModeBackground
			running.Timeout = 0
			return []bgprocess.JobSnapshot{running}
		case "exited":
			return []bgprocess.JobSnapshot{exited}
		case "exited-refused":
			exited.Refusals = new(2)
			return []bgprocess.JobSnapshot{exited}
		case "exited-uncounted":
			exited.Refusals = nil
			return []bgprocess.JobSnapshot{exited}
		}
		return []bgprocess.JobSnapshot{running}
	}
	jobFacts := []string{"has_running", "has_exited", "jobs"}
	repFacts := []string{"can_read.output", "can_read.process_details", "can_read.sandbox_refusals", "token_session_owned_process_control", casegen.AnyFact}

	coords := coordinatorRepsBy(e.cReps,
		func(cr coordRep) bool { return slices.Contains(cr.auth.Offered, "command") },
		func(cr coordRep) string {
			return JobActionKey(cr.auth)
		})
	auths := map[int]hoststate.TurnAuthority{}
	coordKnobs := []casegen.Knob{
		repKnob(repFacts, len(coords), func(i int) string { return coords[i].state.ID }),
		indexKnob("jobs", jobFacts, shapes),
	}
	var workers []workerRep
	seen := map[string]bool{}
	for _, wr := range e.wReps {
		key := JobActionKey(wr.auth)
		commandReachable := slices.Contains(wr.auth.Offered, "command") || slices.Contains(wr.auth.Reader.Requestable(), "command")
		if commandReachable && !seen[key] {
			seen[key] = true
			workers = append(workers, wr)
		}
	}
	workerKnobs := []casegen.Knob{
		repKnob(repFacts, len(workers), func(i int) string { return workers[i].ws.ID }),
		indexKnob("jobs", jobFacts, shapes),
	}
	return []guidanceCase{
		{
			unit: "guidance/command-jobs", recipient: interactions.RecipientCoordinator, knobs: coordKnobs,
			render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
				idx := knobValue[int](coordKnobs, set, "rep")
				jobs := jobsFor(shapes[knobValue[int](coordKnobs, set, "jobs")])
				auth, ok := auths[idx]
				if !ok {
					a, err := hoststate.FreezeTurnAuthorityWithResources(ctx, coords[idx].state, toolcontract.ResourcePresence{CommandJobs: true})
					if err != nil {
						return guidanceRender{}, err
					}
					auth, auths[idx] = a, a
				}
				cr := coordRep{state: coords[idx].state, auth: auth}
				return coordinatorRender(inject.RenderCommandJobsBlock(ctx, e.inj, auth.Reader, "sess-jobs", jobs, e.now, "coordinator"), cr), nil
			},
		},
		{
			unit: "guidance/command-jobs", recipient: interactions.RecipientWorker, knobs: workerKnobs,
			render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
				wr := workers[knobValue[int](workerKnobs, set, "rep")]
				jobs := jobsFor(shapes[knobValue[int](workerKnobs, set, "jobs")])
				return workerRender(inject.RenderCommandJobsBlock(ctx, e.inj, wr.auth.Reader, "wsess-jobs", jobs, e.now, "worker"), wr), nil
			},
		},
	}, nil
}

// executionStateCases render inject.RenderExecutionStateMessage over
// transcript windows after one user intent, in one tool batch: rejected
// writes to distinct paths and failed commands, each none, one, or more than
// the row cap, with and without a declared project check.
func executionStateCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	knobs := []casegen.Knob{
		{Name: "operations", Facts: []string{"operations", "operations_omitted"}, Values: []any{1, 0, 4}, Labels: []string{"one", "none", "over-cap"}},
		{Name: "executions", Facts: []string{"executions", "executions_omitted"}, Values: []any{0, 1, 4}, Labels: []string{"none", "one", "over-cap"}},
		indexKnob("ended", []string{"executions", "verdict_stated"}, []string{"no-check", "check"}),
		indexKnob("declared", []string{"declared_command"}, []string{"none", "declared"}),
	}
	return []guidanceCase{{
		unit: "guidance/execution-state", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			window := []api.Message{{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Fix the build."}}
			result := func(tool string, i int, args map[string]any, receipt api.InvocationReceipt) api.Message {
				call := fmt.Sprintf("%s-%d", tool, i)
				receipt.ID, receipt.Tool, receipt.ToolCallID, receipt.ArgsDigest = "inv-"+call, tool, call, "digest-"+call
				return api.Message{ID: "m-" + call, Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
					Tool: tool, ToolCallID: call, AssistantMessageID: "a-1", ToolArgs: args, Invocation: &receipt,
				}}
			}
			for i := range knobValue[int](knobs, set, "operations") {
				window = append(window, result("write", i, map[string]any{"path": fmt.Sprintf("src/f%d.go", i)},
					api.InvocationReceipt{Status: api.InvocationStatusRejected, Invoked: new(i%2 == 1), Failure: &api.InvocationFailure{Code: "PATH_DENIED"}}))
			}
			for i := range knobValue[int](knobs, set, "executions") {
				message := result("command", i, map[string]any{"command": fmt.Sprintf("go test ./pkg%d", i), "cwd": "@primary", "verification": knobValue[int](knobs, set, "ended") == 1},
					[]api.InvocationReceipt{
						{Status: api.InvocationStatusCompleted, Invoked: new(true), SourceVerdict: api.SourceVerdictFailed},
						{Status: api.InvocationStatusInterrupted},
						{Status: api.InvocationStatusInterrupted, Invoked: new(false)},
					}[i%3])
				if receipt := message.ToolResult.Invocation; receipt.Status == api.InvocationStatusCompleted {
					message.ToolResult.CommandProgram = &api.CommandProgramReceipt{
						ID: "prog-" + receipt.ID, ParentReceiptID: receipt.ID, State: api.CommandProgramStateCompleted, StatusCode: new(1),
					}
				}
				window = append(window, message)
			}
			declared := ""
			if knobValue[int](knobs, set, "declared") == 1 {
				declared = "./task check"
			}
			msg := inject.RenderExecutionStateMessage(ctx, e.inj, "sess-exec", window, inject.ExecutionStateScope{Check: declared})
			return e.unscopedRender(msg.Content), nil
		},
	}}, nil
}

// specPostureCases render guidance.RenderSpecPostureRejectBlock for every
// bundled rule that names a phase, with and without a bound plan.
func specPostureCases(_ context.Context, _ *guidanceCaseEnv) ([]guidanceCase, error) {
	packs, err := rules.LoadBundledRuleConfigs()
	if err != nil {
		return nil, err
	}
	var phased []rules.RuleEntry
	var labels []string
	for _, pack := range packs {
		for _, rule := range pack.Rules {
			if rule.Then.Deny.PlanMilestone != "" {
				phased = append(phased, rule)
				labels = append(labels, rule.ID)
			}
		}
	}
	knobs := []casegen.Knob{
		indexKnob("rule", []string{"phase_required", "phase_name", "required"}, labels),
		indexKnob("bound", []string{"blueprint_path"}, []string{"", "bound"}),
	}
	return []guidanceCase{{
		unit: "guidance/reject/spec-posture-block", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			eval := rules.EvalContext{EvalContext: conditions.EvalContext{Ctx: ctx}}
			if knobValue[int](knobs, set, "bound") == 1 {
				eval.BlueprintPath = settingsoverlay.DirName() + "/blueprints/ship-it.md"
			}
			out, err := phased[knobValue[int](knobs, set, "rule")].Deny(ctx, eval)
			if err != nil {
				return guidanceRender{}, err
			}
			text, err := guidance.RenderSpecPostureRejectBlock(ctx, "sess-spec", "task", *out, guidance.PlanProgress{},
				map[string]string{"what": "Writes wait for the research phase.", "fix": "Finish the research phase first."}, nil)
			if err != nil {
				return guidanceRender{}, err
			}
			return guidanceRender{text: text, recipientless: true}, nil
		},
	}}, nil
}

// boardOrientationCases render inject.RenderBoardOrientationInject for a
// two-folder project whose second folder's brief fits the budget, beside one
// the board marked truncated.
func boardOrientationCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(cr coordRep) bool { return cr.state.RootCount > 1 },
		func(cr coordRep) string { return fmt.Sprint(cr.auth.Reader.Facts()["coordination_records"]) })
	if len(reps) == 0 {
		return nil, fmt.Errorf("no stock coordinator with two folders")
	}
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("secondary", []string{"root.truncated"}, []string{"fits", "truncated"}),
		indexKnob("holds", []string{"reserved_paths_unread"}, []string{"read", "unread"}),
	}
	legendKnobs := []casegen.Knob{repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID })}
	for _, label := range boardRowLabels {
		legendKnobs = append(legendKnobs, indexKnob(label, []string{"board_rows"}, []string{"absent", "shown"}))
	}
	return []guidanceCase{{
		unit: "guidance/board-orientation", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			snap := api.BoardSnapshot{
				Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12},
				OrientationRoots: []api.BoardOrientationRoot{
					{Label: "primary", IsPrimary: true, Brief: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12}},
					{Label: "docs", Brief: api.RepoBrief{Languages: []string{"Markdown"}, FileCount: 3}, Truncated: knobValue[int](knobs, set, "secondary") == 1},
				},
			}
			packboard.EnrichSnapshotReservations(&snap, nil, knobValue[int](knobs, set, "holds") == 1)
			text, err := inject.RenderBoardOrientationInject(ctx, e.inj, cr.auth.Reader, "sess-board-ct09", snap, packboard.InjectScopeFull, false, false, e.now)
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}, {
		unit: "guidance/board-orientation", recipient: interactions.RecipientCoordinator, knobs: legendKnobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](legendKnobs, set, "rep")]
			var rows []string
			for _, label := range boardRowLabels {
				if knobValue[int](legendKnobs, set, label) == 1 {
					rows = append(rows, label+": shown")
				}
			}
			lines := make([]map[string]any, len(rows))
			for i, row := range rows {
				lines[i] = map[string]any{"text": row}
			}
			text, err := e.inj.RenderWithReader(ctx, cr.auth.Reader, "board-orientation", map[string]any{
				"include_scan_legend": true, "lines": lines, "board_rows": packboard.RowNames(rows),
			})
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}}, nil
}

// boardRowLabels are the board rows that the legend explains.
var boardRowLabels = []string{
	"Now", "Worktree", "Other repos", "Scan", "Worker", "Work", "Reserved paths (active)", "Overlay plan", "Merge", "Flags",
}

// workerRepsBy keeps the first stock worker recipient of each distinct key.
func workerRepsBy(reps []workerRep, keep func(workerRep) bool, key func(workerRep) string) []workerRep {
	var out []workerRep
	seen := map[string]bool{}
	for _, wr := range reps {
		if wr.ws.Overlay.ID != "stock" || !keep(wr) {
			continue
		}
		if k := key(wr); !seen[k] {
			seen[k] = true
			out = append(out, wr)
		}
	}
	return out
}

// workerTaskAssignmentCases render inject.RenderWorkerTaskAssignment, once per
// distinct set of record changes the worker may ask for, for read and write scopes
// over each overlay view kind, a review-coverage binding that does or does not
// require coverage, and a scope path the outline reads from this package's
// sources.
func workerTaskAssignmentCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := workerRepsBy(e.wReps, func(workerRep) bool { return true },
		func(wr workerRep) string {
			return fmt.Sprintf("%t|%s|%v", wr.auth.Reader.Held()["command_mutation"], offers(wr.auth), []any{wr.auth.Reader.Facts()["can_write"], wr.auth.Reader.Facts()["can_read"]})
		})
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].ws.ID }),
		indexKnob("mode", []string{"scope_mode", "scope_has_git", "linked_checkout", "view_kind"}, []string{"read", "write", "write-mounted"}),
		indexKnob("coverage", []string{"coverage_assignment", "coverage_required"}, []string{"none", "required", "optional"}),
		indexKnob("inventory", []string{"scan_inventory"}, []string{"none", "bound"}),
		indexKnob("paths", []string{"file_orientations", "file.symbols_elided"}, []string{"none", "file"}),
		indexKnob("elisions", []string{"elisions", "note.list"}, []string{"none", "all"}),
	}
	return []guidanceCase{{
		unit: "guidance/worker-task-assignment", recipient: interactions.RecipientWorker, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			wr := reps[knobValue[int](knobs, set, "rep")]
			in := inject.WorkerTaskAssignmentInput{
				Reader: wr.auth.Reader, SessionID: "wsess-assign", ProjectDir: ".", AgentType: wr.ws.AgentID,
				WorkerName: "w-alpha", WorkerJobID: "job-1",
				Scope: api.TaskScope{Mode: api.TaskScopeModeRead},
			}
			// A write leg goes to a mutation-capable worker; its overlay view is
			// materialized by default or mounted.
			if mode := knobValue[int](knobs, set, "mode"); mode > 0 {
				if !wr.auth.Reader.Held()["command_mutation"] {
					return guidanceRender{}, nil
				}
				in.Scope.Mode = api.TaskScopeModeWrite
				if mode == 2 {
					in.ViewKind = "mounted"
				}
			}
			if knobValue[int](knobs, set, "paths") == 1 {
				in.Scope.Paths = []string{"overlay_skills.go"}
			}
			if knobValue[int](knobs, set, "inventory") == 1 {
				in.ScanInventory = `{"scan_ids":["scan-1"],"next_offset":20}`
			}
			if knobValue[int](knobs, set, "elisions") == 1 {
				over := func(n int, prefix string) []string {
					out := make([]string, n)
					for i := range out {
						out[i] = fmt.Sprintf("%s-%d", prefix, i)
					}
					return out
				}
				in.ProjectDir = "../../../.."
				in.Scope.Paths = append([]string{"pkg/api/types.generated.go"}, over(inject.MaxScopePaths, "src/part")...)
				in.Attachments = make([]promptattach.ForwardedAttachment, inject.MaxForwardedAttachments+1)
				for i := range in.Attachments {
					in.Attachments[i] = promptattach.ForwardedAttachment{
						Filename: fmt.Sprintf("a%d.txt", i), MIME: "text/plain",
						Path: fmt.Sprintf("prompt-attachments/x/a%d.txt", i), Kind: promptattach.ForwardedPayload,
					}
				}
				fields := make([]inject.RecordedVerdictField, inject.MaxRecordedVerdictFields+1)
				for i := range fields {
					fields[i] = inject.RecordedVerdictField{Name: fmt.Sprintf("f%d", i), Value: "ok"}
				}
				in.HandedOver = []string{"notes.md", "reference"}
				in.RecordedVerdicts = make([]inject.RecordedVerdict, inject.MaxRecordedVerdicts+1)
				for i := range in.RecordedVerdicts {
					in.RecordedVerdicts[i] = inject.RecordedVerdict{Phase: "claims", EvidenceKey: fmt.Sprintf("k%d", i), Fields: fields}
				}
			}
			switch knobValue[int](knobs, set, "coverage") {
			case 1:
				in.CoverageAssignment = &reviewcoverage.Binding{ID: "cov-1", RunID: "run-1", Phase: "challenge", WorkID: "work-1", Agent: wr.ws.AgentID, CoverageRequired: true}
			case 2:
				in.CoverageAssignment = &reviewcoverage.Binding{ID: "cov-2", RunID: "run-1", Phase: "challenge", WorkID: "work-2", Agent: wr.ws.AgentID}
			}
			text, err := inject.RenderWorkerTaskAssignment(ctx, e.inj, in)
			if err != nil {
				return guidanceRender{}, err
			}
			return workerRender(text, wr), nil
		},
	}}, nil
}

// workerLegCases render inject.RenderWorkerLegInject with and without a
// result under review, isolated or not, over each overlay view kind.
func workerLegCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := workerRepsBy(e.wReps, func(workerRep) bool { return true },
		func(wr workerRep) string {
			return fmt.Sprint(wr.auth.Reader.Facts()["coordination_records"]) +
				fmt.Sprintf("|res=%v", wr.auth.Reader.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormInsert, "path") &&
					wr.auth.Reader.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormDelete))
		})
	knobs := []casegen.Knob{
		repKnob([]string{"coordination_records", casegen.AnyFact}, len(reps), func(i int) string { return reps[i].ws.ID }),
		indexKnob("review", []string{"review_handle"}, []string{"none", "result"}),
		{Name: "workspace_kind", Facts: []string{"workspace_kind", "requires_isolation"}, Values: []any{
			string(api.WorkerWorkspaceKindProject),
			string(api.WorkerWorkspaceKindOwnFolder),
			string(api.WorkerWorkspaceKindReviewedState),
			string(api.WorkerWorkspaceKindUnreadable),
		}},
		indexKnob("holds", []string{"reserved_paths_unread"}, []string{"read", "unread"}),
		{Name: "view", Facts: []string{"view_kind"}, Values: []any{"materialized", "mounted"}},
		indexKnob("reserved", []string{"reserved_paths"}, []string{"none", "held"}),
		indexKnob("partial", []string{"partial_collections", "item.list"}, []string{"none", "cut"}),
		{Name: "others", Facts: []string{"other_workers"}, Values: []any{
			string(inject.OtherWorkersNone), string(inject.OtherWorkersOpen), string(inject.OtherWorkersUnread),
		}},
	}
	return []guidanceCase{{
		unit: "guidance/worker-leg", recipient: interactions.RecipientWorker, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			wr := reps[knobValue[int](knobs, set, "rep")]
			kind := api.WorkerWorkspaceKind(knobValue[string](knobs, set, "workspace_kind"))
			lc := inject.WorkerLegContext{
				LegID: "leg-1", AgentType: wr.ws.AgentID, WorkflowID: "implement", PhaseID: "execute",
				WorkspaceKind:       kind,
				RequiresIsolation:   kind == api.WorkerWorkspaceKindOwnFolder,
				ViewKind:            knobValue[string](knobs, set, "view"),
				ReservedPathsUnread: knobValue[int](knobs, set, "holds") == 1,
				OtherWorkers:        inject.OtherWorkers(knobValue[string](knobs, set, "others")),
			}
			if knobValue[int](knobs, set, "review") == 1 {
				lc.ReviewHandle = "rev-1"
			}
			if knobValue[int](knobs, set, "reserved") == 1 {
				lc.ReservedPaths = []inject.ReservedPath{{Path: "pkg/a.go", Worker: "w-1", LegLabel: "leg-a"}}
			}
			if knobValue[int](knobs, set, "partial") == 1 {
				over := pongoplain.MaxCollectionItems + 1
				stringsOf := func(prefix string) []string {
					out := make([]string, over)
					for i := range out {
						out[i] = fmt.Sprintf("%s-%d", prefix, i)
					}
					return out
				}
				lc.Checklist = stringsOf("step")
				lc.FailedLeaves = stringsOf("leaf")
				lc.CompletionCriteria = stringsOf("criterion")
				lc.ScanDigest = stringsOf("finding")
				lc.LayoutTopLevel = stringsOf("dir")
				lc.SiblingNotes = make([]inject.SiblingNote, over)
				for i := range lc.SiblingNotes {
					lc.SiblingNotes[i] = inject.SiblingNote{ID: int64(i + 1), Agent: "explorer", Summary: fmt.Sprintf("note %d", i)}
				}
				lc.ReservedPaths = make([]inject.ReservedPath, over)
				for i := range lc.ReservedPaths {
					lc.ReservedPaths[i] = inject.ReservedPath{Path: fmt.Sprintf("pkg/f%d.go", i), Worker: "w-1"}
				}
			}
			text, err := inject.RenderWorkerLegInject(ctx, e.inj, wr.auth.Reader, "wsess-leg", lc)
			if err != nil {
				return guidanceRender{}, err
			}
			return workerRender(text, wr), nil
		},
	}}, nil
}
