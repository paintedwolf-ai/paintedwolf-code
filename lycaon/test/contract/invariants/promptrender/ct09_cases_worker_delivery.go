package promptrender

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
)

// The host renders a worker's round and both sides' message pages without a
// reader, so their guards are unscoped. Their claims are checked against the
// agent each one reaches.

// messageReader is an agent a message page reaches.
type messageReader struct {
	recipient inject.WorkerMessageRecipient
	label     string
	render    func(text string) guidanceRender
}

func messageReaders(e *guidanceCaseEnv) []messageReader {
	var out []messageReader
	for _, cr := range coordinatorRepsBy(e.cReps, func(coordRep) bool { return true },
		func(cr coordRep) string { return string(cr.state.SessionMode) + "/" + string(cr.state.Posture) }) {
		out = append(out, messageReader{inject.RecipientCoordinator, cr.state.ID, func(text string) guidanceRender { return coordinatorRender(text, cr) }})
	}
	for _, wr := range stockWorkerAgents(e) {
		out = append(out, messageReader{inject.RecipientWorker, wr.ws.ID, func(text string) guidanceRender { return workerRender(text, wr) }})
	}
	return out
}

// stockWorkerAgents is one worker of each stock agent.
func stockWorkerAgents(e *guidanceCaseEnv) []workerRep {
	return workerRepsBy(e.wReps, func(workerRep) bool { return true },
		func(wr workerRep) string { return wr.ws.AgentID })
}

// workerMessageCases renders inject.RenderWorkerMessagesBlock for every
// reader over the values a message may carry, the page's length and whether
// more follow.
func workerMessageCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	readers := messageReaders(e)
	knobs := []casegen.Knob{
		repKnob([]string{"recipient", "message.worker"}, len(readers), func(i int) string { return readers[i].label }),
		{Name: "count", Facts: []string{"message_count", "forloop.Last"}, Values: []any{1, 2}},
		indexKnob("reply", []string{"message.reply_to"}, []string{"none", "set"}),
		{Name: "needs_reply", Facts: []string{"has_needs_reply", "message.needs_reply"}, Values: []any{false, true}},
		indexKnob("text", []string{"message.body", "message.artifact"}, []string{"body", "artifact", "both"}),
		{Name: "more", Facts: []string{"more"}, Values: []any{false, true}},
	}
	block := func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (inject.WorkerMessagesBlock, messageReader, error) {
		reader := readers[knobValue[int](knobs, set, "rep")]
		lines := make([]inject.WorkerMessageLine, knobValue[int](knobs, set, "count"))
		for i := range lines {
			lines[i] = inject.WorkerMessageLine{Worker: "worker-1", Seq: int64(i + 2), NeedsReply: knobValue[bool](knobs, set, "needs_reply")}
			if knobValue[int](knobs, set, "reply") == 1 {
				lines[i].ReplyToSeq = 1
			}
			if text := knobValue[int](knobs, set, "text"); text != 1 {
				lines[i].Body = "The parser reads both forms."
			}
			if text := knobValue[int](knobs, set, "text"); text != 0 {
				lines[i].ArtifactRef = "notes/parser.md"
			}
		}
		out, err := inject.RenderWorkerMessagesBlock(ctx, e.inj, "sess-messages", reader.recipient, lines, knobValue[bool](knobs, set, "more"))
		return out, reader, err
	}
	return []guidanceCase{{
		unit: "guidance/worker-messages", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			out, reader, err := block(ctx, e, set)
			return reader.render(out.Header), err
		},
	}, {
		unit: "guidance/worker-message-content", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			out, reader, err := block(ctx, e, set)
			return reader.render(out.Messages), err
		},
	}}, nil
}

// workerRoundContentCases renders the content of inject.RenderWorkerRoundBlock
// over each section of the brief present or absent, with or without a
// coordinator supplement and instructions.
func workerRoundContentCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := stockWorkerAgents(e)
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].ws.ID }),
		indexKnob("brief", []string{"charter"}, []string{"brief", "none"}),
		{Name: "instructions", Facts: []string{"messages", "forloop.Last"}, Values: []any{1, 0, 2}},
		indexKnob("known_facts", []string{"part.known_facts"}, []string{"none", "two"}),
		indexKnob("constraints", []string{"part.constraints"}, []string{"none", "two"}),
		indexKnob("done_when", []string{"part.done_when"}, []string{"none", "two"}),
		indexKnob("context_refs", []string{"part.context_refs"}, []string{"none", "two"}),
		indexKnob("shared_context", []string{"part.shared_context"}, []string{"none", "set"}),
		indexKnob("supplement", []string{"part.supplement"}, []string{"none", "set"}),
	}
	return []guidanceCase{{
		unit: "guidance/worker-round-content", recipient: unscopedRecipient, knobs: knobs,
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
			if knobValue[int](knobs, set, "brief") == 1 {
				charter = api.WorkerTaskCharter{}
			}
			frame := inject.WorkerRoundFrame{Ordinal: 1, StartedBy: string(api.WorkerRoundStartedByDispatch), Charter: charter}
			for i := range knobValue[int](knobs, set, "instructions") {
				frame.Instructions = append(frame.Instructions, inject.WorkerMessageLine{Seq: int64(i + 1), Body: "Keep the API."})
			}
			block, err := inject.RenderWorkerRoundBlock(ctx, e.inj, "sess-round", frame)
			return workerRender(block.Messages, reps[knobValue[int](knobs, set, "rep")]), err
		},
	}}, nil
}

// roundOpening is how a round opened and where its workspace started.
type roundOpening struct {
	label                       string
	startedBy                   api.WorkerRoundStartedBy
	workspace, prior, delivered string
	priorLegStatus              api.CompletionLegStatus
}

// roundOpenings are the openings workerrecords.RoundFrame builds. A first
// round is dispatched. A later one carries on after a part, whose result it
// names, or starts for an instruction, which also follows a blocked result.
func roundOpenings() []roundOpening {
	out := []roundOpening{{label: "dispatch", startedBy: api.WorkerRoundStartedByDispatch}}
	for _, ws := range []struct{ workspace, prior string }{
		{"retained", ""}, {"retained", "open"}, {"retained", "shelved"}, {"retained", "landed"},
		{"refreshed", "landed"}, {"reset", "rejected"},
	} {
		state := ws.workspace + "/" + ws.prior
		out = append(out,
			roundOpening{label: "continuation/" + state, startedBy: api.WorkerRoundStartedByContinuation, workspace: ws.workspace, prior: ws.prior, delivered: "res-1"},
			roundOpening{label: "instruction/" + state, startedBy: api.WorkerRoundStartedByInstruction, workspace: ws.workspace, prior: ws.prior},
			roundOpening{label: "instruction-after-blocked/" + state, startedBy: api.WorkerRoundStartedByInstruction, workspace: ws.workspace, prior: ws.prior, priorLegStatus: api.CompletionLegStatusBlocked},
		)
	}
	return out
}

// workerRoundCases renders inject.RenderWorkerRoundBlock on every stock worker
// over how the round opened, its brief and instructions, its bound on results
// ahead and its running subscriptions.
func workerRoundCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := stockWorkerAgents(e)
	openings := roundOpenings()
	openingLabels := make([]string, len(openings))
	for i, o := range openings {
		openingLabels[i] = o.label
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
		indexKnob("opening", []string{"started_by", "round", "workspace", "prior_change", "earlier_results", "delivered_result", "prior_leg_status"}, openingLabels),
		indexKnob("brief", []string{"has_brief"}, []string{"brief", "none"}),
		indexKnob("instructions", []string{"instruction_count"}, []string{"two", "none"}),
		indexKnob("bounds", []string{"results_ahead", "unhandled_results", "next_result_reaches_limit"}, boundLabels),
		indexKnob("carried_subscriptions", []string{"carried_subscriptions"}, []string{"none", "one", "two"}),
	}
	return []guidanceCase{{
		unit: "guidance/worker-round", recipient: unscopedRecipient, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			wr := reps[knobValue[int](knobs, set, "rep")]
			o := openings[knobValue[int](knobs, set, "opening")]
			b := bounds[knobValue[int](knobs, set, "bounds")]
			frame := inject.WorkerRoundFrame{
				Ordinal:          1,
				StartedBy:        string(o.startedBy),
				Workspace:        o.workspace,
				PriorChange:      o.prior,
				DeliveredResult:  o.delivered,
				PriorLegStatus:   string(o.priorLegStatus),
				ResultsAhead:     b.resultsAhead,
				UnhandledResults: b.unhandledResults,
			}
			if o.startedBy != api.WorkerRoundStartedByDispatch {
				frame.Ordinal, frame.EarlierResults = 2, []string{"res-1"}
			}
			if knobValue[int](knobs, set, "brief") == 0 {
				frame.Charter = api.WorkerTaskCharter{Goal: "Fix the parser."}
			}
			if knobValue[int](knobs, set, "instructions") == 0 {
				frame.Instructions = []inject.WorkerMessageLine{{Worker: "coordinator", Seq: 1, Body: "Start with tests."}, {Worker: "coordinator", Seq: 2, Body: "Keep the API."}}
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
