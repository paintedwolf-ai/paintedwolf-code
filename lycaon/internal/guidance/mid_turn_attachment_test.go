package guidance_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type noteTranscript struct {
	rows  []api.Message
	reads int
	runs  int
}

func (n *noteTranscript) add(msg api.Message) *noteTranscript {
	msg.ID = fmt.Sprintf("m%d", len(n.rows))
	n.rows = append(n.rows, msg)
	return n
}

func (n *noteTranscript) ask() *noteTranscript {
	return n.add(api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"})
}

func (n *noteTranscript) say(text string) *noteTranscript {
	return n.add(api.Message{Role: api.MessageRoleAssistant, Content: text})
}

func (n *noteTranscript) read(paths ...string) *noteTranscript {
	for _, path := range paths {
		n.reads++
		n.add(api.Message{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{Name: "read", Args: map[string]any{"path": path}}}})
		n.add(api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{fmt.Sprintf("read#%d", n.reads)},
			Content: fmt.Sprintf(`{"path":%q,"content":"1|x","offset":1,"end_line":1,"limit":1}`, path)})
	}
	return n
}

func (n *noteTranscript) run() *noteTranscript {
	n.runs++
	n.add(api.Message{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{Name: "command", Args: map[string]any{"command": "true"}}}})
	return n.add(api.Message{Role: api.MessageRoleTool, EvidenceHandles: []string{fmt.Sprintf("command#%d", n.runs)},
		Content: `{"ok":true,"stages":[{"command":"true","exit_code":0}]}`})
}

func (n *noteTranscript) reported(child string) *noteTranscript {
	return n.add(api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: child, ChildSessionID: child}})
}

// An update that cites nothing stands on what the model received since it last
// spoke in this request, whatever its words are.
func TestUncitedNoteStandsOnWhatArrivedSinceThePreviousText(t *testing.T) {
	t.Parallel()
	many := make([]string, guidance.ObservedSampleCap+3)
	for i := range many {
		many[i] = fmt.Sprintf("many/f%02d.go", i)
	}
	newest := slices.Clone(many[3:])
	slices.Reverse(newest)
	start := func() *noteTranscript { return new(noteTranscript).ask() }
	for _, tc := range []struct {
		name string
		rows *noteTranscript
		want []string
	}{
		{"the first text covers the request, newest first", start().read("a.go", "b.go"), []string{"b.go", "a.go"}},
		{"only later results after a text", start().read("a.go").say("One.").read("b.go"), []string{"b.go"}},
		{"nothing since the text", start().read("a.go").say("One."), nil},
		{"an earlier request does not count", start().read("a.go").ask().read("b.go"), []string{"b.go"}},
		{"a published note is not a text of its own", func() *noteTranscript {
			n := start().read("a.go").say("One.").read("b.go")
			return n.add(api.Message{Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "One."})
		}(), []string{"b.go"}},
		{"a bounded number", start().read(many...), newest},
		{"a result without a path is named by its handle", start().read("a.go").say("One.").run(), []string{"command#1"}},
		{"a worker's result once it reported", start().read("a.go").say("One.").reported("child"), []string{"worker.go"}},
		{"a worker that has not reported gave nothing", start().read("a.go").say("One."), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			child := new(noteTranscript).ask().read("worker.go")
			reader := ledgertest.CloseoutReader("", []guidance.EvidenceLeg{{ChildSessionID: "child", LegID: "leg"}}, func(id string) []api.Message {
				if id == "child" {
					return child.rows
				}
				return tc.rows.rows
			})
			history := append(slices.Clone(tc.rows.rows), api.Message{ID: "carrier", Role: api.MessageRoleAssistant, Content: "Update."})
			ev, err := guidance.MidTurnEvidence(t.Context(), reader, "parent", history)
			testutil.FailErr(t, "evidence", err)
			received, err := ev.SincePreviousText(t.Context(), reader, "parent", history, "carrier")
			testutil.FailErr(t, "narrow", err)

			audit := func(text string) guidance.MidTurnNoteAudit {
				return guidance.AuditMidTurnNote(guidance.MidTurnNoteInput{Text: text, SurfaceID: "implement_routing", Evidence: ev, Received: received, CitationsRequired: true})
			}
			for _, text := range []string{"Update.", "I looked at a.go and worker.go."} {
				got := audit(text)
				if len(tc.want) == 0 {
					if got.Outcome != guidance.MidTurnWithhold || got.Code != policycode.MidTurnNoteUngrounded.String() {
						t.Fatalf("%q: audit = %+v, want withheld", text, got)
					}
					continue
				}
				if got.Outcome != guidance.MidTurnPublish || got.Grounding.Traced || !got.Grounding.HostAssembled {
					t.Fatalf("%q: audit = %+v, want published with the host's references", text, got)
				}
				var cited []string
				for _, item := range got.Grounding.CitedEvidence {
					name := item.Path
					if name == "" {
						name = item.Handle
					}
					cited = append(cited, name)
				}
				if !slices.Equal(cited, tc.want) {
					t.Fatalf("%q: attached %v, want %v", text, cited, tc.want)
				}
			}
			// The model's own wrong reference is never covered by attached ones.
			if got := audit("See [read#99:1]."); got.Outcome != guidance.MidTurnWithhold || got.Code != policycode.MidTurnNoteHandleUnground.String() {
				t.Fatalf("a wrong reference = %+v", got)
			}
		})
	}
}

// The final answer's own selection takes the newest results first as well, in the
// order they reached the session rather than by kind.
func TestAttachedReferencesFollowArrival(t *testing.T) {
	t.Parallel()
	rows := new(noteTranscript).ask().read("z.go").run().read("a.go").rows
	reader := ledgertest.CloseoutReader("", nil, func(string) []api.Message { return rows })
	ev, err := guidance.UnionCloseoutEvidence(t.Context(), reader, "parent", rows)
	testutil.FailErr(t, "evidence", err)
	report, _ := ev.BindCurrentSample(guidance.CoordinatorCompletionReport{Synthesis: "Done."}, evidence.CitationRoots{})
	if len(report.CitedEvidence) != 2 || report.CitedEvidence[0].Path != "a.go" || report.CitedEvidence[1].Path != "z.go" {
		t.Fatalf("attached %+v, want a.go then z.go", report.CitedEvidence)
	}
}
