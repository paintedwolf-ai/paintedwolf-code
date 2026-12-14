package logview

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFollowEngineSummarizesRecallRecordAndGenericFallbacks(t *testing.T) {
	runRecallEvent := func(t *testing.T, id string, args json.RawMessage, result string) Event {
		t.Helper()
		eng := NewFollowEngine()
		base := LLMRecord{SessionID: "s-" + id, AgentType: "coordinator", Messages: []LLMMessage{
			{ID: "u0", Role: "user", Content: rawStr(t, "seed")},
		}}
		_ = eng.LLMEvents([]LLMRecord{base})

		next := base
		next.Messages = append(append([]LLMMessage{}, base.Messages...),
			LLMMessage{ID: "a-" + id, Role: "assistant", Content: rawStr(t, ""), ToolCalls: []LLMToolCall{
				{Name: "recall", Args: args},
			}},
			LLMMessage{ID: "t-" + id, Role: "tool", Content: rawStr(t, result)},
		)
		for _, ev := range eng.LLMEvents([]LLMRecord{next}) {
			if ev.Kind == EventTool && ev.Tool == "recall" {
				return ev
			}
		}
		t.Fatalf("expected paired recall EventTool for %s", id)
		return Event{}
	}

	t.Run("registered scan record envelope with data delegates to scan summary", func(t *testing.T) {
		ev := runRecallEvent(
			t,
			"scan-data",
			json.RawMessage(`{"record":{"view":"scan.findings","params":{"scan_ids":["s1"]}}}`),
			`[recall#1] {"record":{"view":"scan.findings","data":{"findings":[1,2,3]}}}`,
		)
		if ev.Err || !strings.Contains(ev.Summary, "3 findings") {
			t.Fatalf("recall scan record event = %+v, want non-failed summary with 3 findings", ev)
		}
	})

	t.Run("registered scan record envelope without data falls back to scan label", func(t *testing.T) {
		ev := runRecallEvent(
			t,
			"scan-nodata",
			json.RawMessage(`{"record":{"view":"scan.list"}}`),
			`[recall#2] {"record":{"view":"scan.list"}}`,
		)
		if ev.Err || ev.Summary != "scan" {
			t.Fatalf("recall scan without data event = %+v, want non-failed summary \"scan\"", ev)
		}
	})

	t.Run("generic recall with object args falls back to result line", func(t *testing.T) {
		ev := runRecallEvent(
			t,
			"generic-args",
			json.RawMessage(`{"query":"handle:read#1"}`),
			`[recall#3] {"results":[]}`,
		)
		if ev.Err || ev.Summary != `{"results":[]}` {
			t.Fatalf("generic recall with object args event = %+v, want result line", ev)
		}
	})

	t.Run("generic recall with single-line scalar args summarizes inline args", func(t *testing.T) {
		ev := runRecallEvent(
			t,
			"generic-inline",
			json.RawMessage(`"handle:read#1"`),
			`[recall#4] no matching records`,
		)
		if ev.Err || !strings.Contains(ev.Summary, "handle:read#1") {
			t.Fatalf("generic recall with single-line args event = %+v, want inline args in summary", ev)
		}
	})
}
