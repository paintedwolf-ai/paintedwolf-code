package guidance_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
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

// A final answer's attached references take the newest results first, in the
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
