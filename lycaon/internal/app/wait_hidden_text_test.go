package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/policycode"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type publishingSurface struct{}

func (publishingSurface) PromptTurnSurfaceID(string) string { return "implement_investigate" }

// says records a response that holds text and the next call of the test.
func (a *watchApp) says(t *testing.T, text, program string) {
	t.Helper()
	testutil.FailErr(t, "record the response", sessionstore.NewSQL(a.DB).Transcript.AppendMessages(t.Context(), a.session.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, Content: text,
		ToolCalls: []api.ToolCall{{ID: fmt.Sprintf("call-%d", a.calls+1), Name: "command", Args: map[string]any{"command": program}}},
	}))
}

// A wait whose form only the run shows stays back while the user lacks the
// latest update. What ran before it is done and is not run again.
func TestAWaitThatTheRunComesToIsHeldForAnUnpublishedUpdate(t *testing.T) {
	a := newWatchApp(t)
	a.Sessions.Manager.Coordinator.Guards.SetSurface(publishingSurface{})
	const wait = `q="SELECT 1 FROM tasks WHERE kind = 'scan'"; echo before; wait "$q"; echo after`

	a.says(t, "The scan is running.", wait)
	status, out, raw := a.execute(t, wait)
	if status == 0 || out != "before" || !strings.Contains(raw, policycode.WaitHiddenText.String()) || !strings.Contains(raw, "What ran before it stays done") {
		t.Fatalf("a wait behind an unpublished update: %s", raw)
	}

	own := `true & job=$!; wait "$job"; echo ended`
	a.says(t, "The check is running.", own)
	if out := a.run(t, own); out != "ended" {
		t.Fatalf("a wait for the command's own job: %s", out)
	}

	a.says(t, "", wait)
	testutil.FailErr(t, "publish the update", sessionstore.NewSQL(a.DB).Transcript.AppendMessages(t.Context(), a.session.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Origin: api.MessageOriginModel, Content: "The scan is running.",
	}))
	a.parkedWait(t, wait)
}
