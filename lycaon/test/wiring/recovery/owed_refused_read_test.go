package recovery

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A read whose result is too long to show tells the model nothing, so the next
// turn shows the end it asked for.
func TestAnEndInARefusedResultIsShownByTheNextTurn(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	// A goal has at most 1000 characters. These take three bytes each, so the
	// goal alone is longer than a result may be.
	const limit = 2800
	model := newOwedModel(owedWorker, owedBusy)
	model.goal = "Read main.go. " + strings.Repeat("読", 980)
	h := wiring.BuildForTest(t, model.options(wiring.WithMaxToolResultBytes(limit))...)
	h.Start(t)
	session := startOwedWork(t, h, model)
	model.read = &wire.ToolCall{ID: "read-end", Name: "worker_history", Args: map[string]any{"worker": "path-explorer-1"}}
	model.work.Open()
	testutil.WaitFor(t, "the end is owed", func() bool { return len(owedBeforeStart(t, h, session)) > 0 })
	model.turn.Open()
	waitForOwedShown(t, h, session, owedWorker.last())

	messages, err := h.Store.Transcript.GetMessages(t.Context(), session)
	testutil.FailErr(t, "read the chat", err)
	refused := false
	for _, msg := range messages {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "read-end" {
			refused = strings.Contains(strings.Join(msg.ToolResult.Codes, " "), policycode.ToolResultTooLarge.String())
		}
	}
	var byTurn int
	testutil.FailErr(t, "count what a turn showed", h.DB.QueryRowContext(t.Context(), `SELECT count(*)
		FROM owed_results owed JOIN messages shown ON shown.id = owed.closed_ref
		WHERE owed.session_id = ? AND shown.host_signal_id != ''`, session).Scan(&byTurn))
	if !refused || byTurn != 1 {
		t.Fatalf("the read was refused: %t, and %d results were shown by a turn", refused, byTurn)
	}
}
