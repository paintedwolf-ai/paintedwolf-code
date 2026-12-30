package recovery

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// Scans the host started for an idle session end without waking it, and the
// person's next turn shows each of them once.
func TestScansTheHostStartedAreShownWithTheNextTurn(t *testing.T) {
	const scans = 3
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "first ask", FollowUpText: wiring.MockCoordinatorCloseoutMarkdown("Did the first ask.", "")},
		{Pattern: "second ask", FollowUpText: wiring.MockCoordinatorCloseoutMarkdown("Did the second ask.", "")},
	}})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	h.Start(t)
	project := h.ProjectDir(t, "project")
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, project)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	prompt := func(text string) {
		t.Helper()
		_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), sess.ID, text)
		testutil.FailErr(t, text, err)
		wiring.WaitForSessionIdleGate(t, h, t.Context(), sess.ID)
	}
	prompt("first ask")
	for i := range scans {
		source := fmt.Sprintf("package main\n\nconst change = %d\n", i)
		testutil.FailErr(t, "change source", os.WriteFile(filepath.Join(project, "main.go"), []byte(source), 0o600))
		_, err := h.Server.Admin.Scan.Cadence.RequestFull(t.Context(), project, nil, wire.ScanTriggerPhaseEnter,
			scan.FullScanContext{SessionID: sess.ID, ProjectID: sess.ProjectID})
		testutil.FailErr(t, "start scan", err)
		testutil.WaitFor(t, "the scan's end is owed", func() bool {
			_, open := owedCounts(t, h, sess.ID)
			return open == i+1
		})
	}
	// A result that was removed says nothing and holds up no other.
	_, err = h.DB.ExecContext(t.Context(), `INSERT INTO owed_results (session_id, kind, source_id, opened_at)
		SELECT session_id, kind, 'removed', opened_at FROM owed_results WHERE session_id = ? LIMIT 1`, sess.ID)
	testutil.FailErr(t, "owe a scan that was removed", err)
	prompt("second ask")

	if all, open := owedCounts(t, h, sess.ID); all != scans+1 || open != 0 {
		t.Fatalf("%d scans are owed and %d of them still open, want %d and 0", all, open, scans+1)
	}
	messages, err := h.Store.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)
	shown := 0
	for _, msg := range messages {
		if msg.HostSignalID == anchor.ScanFinished.String() {
			shown++
		}
	}
	if shown != scans {
		t.Errorf("%d messages show %d scans", shown, scans)
	}
	var hostTurns int
	testutil.FailErr(t, "count turns no person started", h.DB.QueryRowContext(t.Context(),
		`SELECT count(*) FROM turns WHERE session_id = ? AND origin != 'user'`, sess.ID).Scan(&hostTurns))
	if hostTurns != 0 {
		t.Errorf("%d turns started for scans nobody asked for", hostTurns)
	}
}
