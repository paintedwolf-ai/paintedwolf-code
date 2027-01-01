package wiring

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Text after a command needs a citation of its own. Without one it is withheld, and
// the model is told so once until an update of its own is published. A new request
// starts with nothing to cite again, even when an earlier turn left evidence in the
// ledger.
func TestMidTurnRequirementFollowsWhatTheModelCanCite(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	told := map[string]int{}
	tell := func(step string, req modelcall.CompletionRequest) {
		for _, msg := range req.Messages {
			told[step] += strings.Count(msg.Content, "Code: MID_TURN_NOTE_UNGROUNDED")
		}
	}
	script := &CitableScriptLLM{Steps: []CitableStep{
		{Command: "cat -n notes.txt"},
		{Text: func(modelcall.CompletionRequest) string { return "Uncited after a file was delivered." }, Command: "echo one"},
		{Text: func(modelcall.CompletionRequest) string { return "Uncited again." }, Command: "echo again"},
		{Text: func(req modelcall.CompletionRequest) string {
			tell("before the update", req)
			return "Cited by path [notes.txt:2]."
		}, Command: "echo two"},
		{Text: func(modelcall.CompletionRequest) string { return "Uncited after the update." }, Command: "echo three"},
		{Text: func(req modelcall.CompletionRequest) string {
			tell("after the update", req)
			return "The notes hold two lines [notes.txt:1]."
		}},
		{Text: func(modelcall.CompletionRequest) string { return "Nothing here to cite yet." }},
	}}
	h := BuildForTest(t, WithLLMClient(script))
	dir := t.TempDir()
	testutil.FailErr(t, "seed notes", os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("first note\nsecond note\n"), 0o644))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, t.Context(), sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "first request")
	testutil.FailErr(t, "first prompt", err)
	_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "second request")
	testutil.FailErr(t, "second prompt", err)

	msgs, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read messages", err)
	var notes []wire.Message
	var last wire.Message
	for _, msg := range msgs {
		if wire.IsAgentNoteMessage(msg) {
			notes = append(notes, msg)
		}
		if msg.Role == wire.MessageRoleAssistant && len(msg.ToolCalls) == 0 && !wire.IsAgentNoteMessage(msg) {
			last = msg
		}
	}
	if told["before the update"] != 1 || told["after the update"] != 2 {
		t.Fatalf("the model was told %v times that its text was withheld; notes = %+v", told, notes)
	}
	if len(notes) != 1 || !strings.Contains(notes[0].Content, "notes.txt#L2") {
		t.Fatalf("notes = %+v, want the cited one", notes)
	}
	if g := notes[0].Grounding; g == nil || !g.Traced || g.HostAssembled {
		t.Fatalf("cited grounding = %+v", g)
	}
	if last.Content != "Nothing here to cite yet." || last.Grounding == nil || !last.Grounding.EvidenceOptional || last.Grounding.HostAssembled {
		t.Fatalf("closeout with nothing to cite = %q grounding %+v", last.Content, last.Grounding)
	}
}
