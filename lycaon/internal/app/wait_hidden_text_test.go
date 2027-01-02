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

// Point 5: A wait whose condition is already met returns immediately and is not
// refused with WAIT_HIDDEN_TEXT even while unpublished mid-turn text is pending.
func TestAWaitWhoseConditionIsAlreadyMetIsNotRefusedForHiddenText(t *testing.T) {
	a := newWatchApp(t)
	a.Sessions.Manager.Coordinator.Guards.SetSurface(publishingSurface{})

	// Seed a condition that is already met: a shared_findings row exists in the session records.
	if out := a.run(t, `sqlite3 "$db/records.db" "INSERT INTO shared_findings(summary, body) VALUES ('ready', 'done')"`); strings.Contains(out, "Rejected:") {
		t.Fatalf("seed shared_findings row failed: %s", out)
	}

	const metWait = `wait "SELECT summary FROM shared_findings WHERE summary = 'ready'"`
	a.says(t, "Checking whether the finding is already recorded.", metWait)
	history, err := sessionstore.NewSQL(a.DB).Transcript.GetMessages(t.Context(), a.session.ID)
	testutil.FailErr(t, "load history", err)
	if _, _, err := a.Sessions.Manager.Coordinator.Guards.BeforeTool(t.Context(), a.session, history, "command", map[string]any{"command": metWait}); err != nil {
		t.Fatalf("BeforeTool wrongly refused already-met wait: %v", err)
	}
	status, out, raw := a.execute(t, metWait)
	if status != 0 || !strings.Contains(out, "ready") || strings.Contains(raw, policycode.WaitHiddenText.String()) {
		t.Fatalf("already-met wait was refused or failed: status=%d out=%q raw=%s", status, out, raw)
	}

	// Contrast: an unmet wait with the same unpublished text is still refused.
	const unmetWait = `wait "SELECT summary FROM shared_findings WHERE summary = 'missing'"`
	a.says(t, "Still waiting on blocked item.", unmetWait)
	status, _, raw = a.execute(t, unmetWait)
	if status == 0 || !strings.Contains(raw, policycode.WaitHiddenText.String()) {
		t.Fatalf("unmet wait should be refused with WAIT_HIDDEN_TEXT: status=%d raw=%s", status, raw)
	}
}
