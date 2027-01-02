package api

import (
	"fmt"
	"reflect"
	"slices"
	"testing"
)

// guidanceSteps are the ways a chat grows between two requests: each kind of
// host notice, and each event that can settle one.
func guidanceSteps() map[string]func(n int) []Message {
	id := func(name string, n int) string { return fmt.Sprintf("%s-%d", name, n) }
	notice := func(kind MessageKind, signal string, parts ...MessageContentPart) func(int) []Message {
		return func(n int) []Message {
			return []Message{{
				ID: id("notice", n), Role: MessageRoleUser, Origin: MessageOriginHost, Authority: ContentAuthoritySystem,
				Visibility: MessageVisibilityInternal, Kind: kind, HostSignalID: signal, Content: signal, ContentParts: parts,
			}}
		}
	}
	reply := func(n int) Message { return Message{ID: id("reply", n), Role: MessageRoleAssistant, Content: "done"} }
	repair := RepairSignal(ToolFeedback{Code: "A_CODE"})
	steps := map[string]func(int) []Message{
		"notice":          notice("", "coordinator-notice"),
		"repair":          notice(MessageKindCoordinatorGuidance, repair),
		"other repair":    notice(MessageKindCoordinatorGuidance, RepairSignal(ToolFeedback{Code: "B_CODE"})),
		"policy feedback": notice(MessageKindCoordinatorGuidance, HostSignalPolicyFeedback),
		"policy feedback for the next turn": notice(MessageKindCoordinatorGuidance, HostSignalPolicyFeedback,
			MessageContentPart{Source: ContentSourcePolicyFeedback, Content: `{"retain":"` + PolicyFeedbackRetainNextTurn + `"}`}),
		"refusal of a withdrawn draft": func(n int) []Message {
			return notice(MessageKindCoordinatorGuidance, DraftRecoverySignal(id("withdrawn", n), "refusal"))(n)
		},
		"request": func(n int) []Message {
			return []Message{{ID: id("request", n), Role: MessageRoleUser, Origin: MessageOriginUser, Content: "go on"}}
		},
		"reply": func(n int) []Message { return []Message{reply(n)} },
		"tool round": func(n int) []Message {
			call := id("call", n)
			return []Message{
				{ID: id("round", n), Role: MessageRoleAssistant, ToolCalls: []ToolCall{{ID: call, Name: "command"}}},
				{ID: id("result", n), Role: MessageRoleTool, Content: "ok", ToolResult: &ToolResult{ToolCallID: call, Tool: "command", Content: "ok"}},
			}
		},
	}
	for _, kind := range AllMessageKindValues() {
		if kind.IsLiveHostSignal() {
			steps["signal "+string(kind)] = notice(kind, "wake")
		}
	}
	return steps
}

// everyChat visits every chat of up to depth steps after a first request.
func everyChat(depth int, visit func(names []string, sent [][]Message)) {
	steps := guidanceSteps()
	names := make([]string, 0, len(steps))
	for name := range steps {
		names = append(names, name)
	}
	slices.Sort(names)
	var grow func(path []string, sent [][]Message)
	grow = func(path []string, sent [][]Message) {
		visit(path, sent)
		if len(path) == depth {
			return
		}
		for _, name := range names {
			next := slices.Concat(sent[len(sent)-1], steps[name](len(path)))
			grow(append(slices.Clone(path), name), append(slices.Clone(sent), next))
		}
	}
	grow(nil, [][]Message{{{ID: "first", Role: MessageRoleUser, Origin: MessageOriginUser, Content: "go"}}})
}

func TestARequestKeepsWhatAnEarlierOneCarried(t *testing.T) {
	everyChat(4, func(names []string, sent [][]Message) {
		if len(sent) < 2 {
			return
		}
		before := FilterProviderPromptHistory(sent[len(sent)-2])
		after := FilterProviderPromptHistory(sent[len(sent)-1])
		if len(after) < len(before) || !reflect.DeepEqual(after[:len(before)], before) {
			t.Fatalf("%v: the last step changed what was sent\nbefore %+v\nafter  %+v", names, before, after)
		}
	})
}

func TestASummaryLeavesOutOnlySettledNotices(t *testing.T) {
	everyChat(3, func(names []string, sent [][]Message) {
		history := sent[len(sent)-1]
		kept := FilterSummaryHistory(history)
		at := 0
		for i, msg := range FilterPromptHistory(history) {
			if at < len(kept) && kept[at].ID == msg.ID {
				at++
				continue
			}
			if !IsInternalHostUserNudge(msg) || msg.Kind.IsLiveHostSignal() {
				t.Fatalf("%v: the summary leaves out %+v", names, msg)
			}
			if i == len(history)-1 {
				t.Fatalf("%v: the summary leaves out the newest notice", names)
			}
		}
		if at != len(kept) {
			t.Fatalf("%v: the summary holds rows the history does not: %+v", names, kept)
		}
		active, replied := 0, false
		for _, msg := range slices.Backward(kept) {
			if replied && DraftRecoveryTarget(msg) != "" {
				t.Fatalf("%v: the summary holds a refusal that a reply has settled: %+v", names, msg)
			}
			replied = replied || (msg.Role == MessageRoleAssistant && len(msg.ToolCalls) == 0)
			if IsActiveRepair(msg) {
				active++
			}
		}
		if active > 1 {
			t.Fatalf("%v: the summary holds %d repairs", names, active)
		}
	})
}
