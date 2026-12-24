package wiring

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// The requests a model receives name the database of each folder the chat
// holds. Once a folder is taken away, what the host says next names only the
// databases that remain. A reader without Python is told of the command alone.
func TestRequestsNameTheDatabasesOfHeldFolders(t *testing.T) {
	oracle := newReachOracle(t)
	surfaces, err := config.Read(config.CoordinatorSurface)
	testutil.FailErr(t, "read tool surfaces", err)
	configtest.Overlay(t, map[config.Rel]string{
		config.CoordinatorSurface: strings.NewReplacer(" python,", "", "    - python\n", "").Replace(string(surfaces)),
	})
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: reachResponses()}))
	h := BuildForTest(t, WithLLMClient(rec), WithDecider(decide.Absent{}), withGlobalApprovalPosture(gate.PostureBalanced))
	ctx := t.Context()
	h.Start(t)
	base := t.TempDir()
	kept, taken := filepath.Join(base, "-kept"), filepath.Join(base, "taken")
	for _, dir := range []string{kept, taken} {
		testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o755))
	}
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	attachRootOverHTTP(t, h, sess.ProjectID, kept)
	attached := attachRootOverHTTP(t, h, sess.ProjectID, taken)

	said := map[string]bool{}
	// next submits a prompt and returns what the host says for the first time.
	next := func() string {
		t.Helper()
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "what is here")
		testutil.FailErr(t, "prompt", err)
		WaitForSessionIdleGate(t, h, ctx, sess.ID)
		requests := conversationRequests(rec)
		if len(requests) == 0 {
			t.Fatal("no request was sent")
		}
		req := requests[len(requests)-1]
		current, err := h.Store.Sessions.Get(ctx, sess.ID)
		testutil.FailErr(t, "reload session", err)
		if bad := oracle.check(t, req, h.Sessions.Manager.Profiles.ForSession(ctx, current)); len(bad) != 0 {
			t.Errorf("the request names what it does not offer: %v", bad)
		}
		if slices.ContainsFunc(req.Tools, func(m tools.ToolMeta) bool { return m.Name == "python" }) {
			t.Fatal("this reader was meant to have no Python")
		}
		return freshHostText(req, said)
	}

	const keptOperand, takenOperand = `"$db/-kept.db"`, `"$db/taken.db"`
	first := next()
	if !strings.Contains(first, keptOperand) || !strings.Contains(first, takenOperand) || strings.Contains(first, "sqlite3.connect(") {
		t.Fatalf("first request:\n%s", first)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/v1/projects/"+sess.ProjectID+"/roots/"+attached.ID, nil)
	req.Header.Set("Authorization", "Bearer "+h.APIToken)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("take the folder away: %d %s", w.Code, w.Body.String())
	}
	second := next()
	if !strings.Contains(second, keptOperand) || strings.Contains(second, takenOperand) {
		t.Fatalf("after the folder was taken away:\n%s", second)
	}
}

// freshHostText returns the host's text of a request that no earlier one held.
func freshHostText(req modelcall.CompletionRequest, said map[string]bool) string {
	var out []string
	for _, m := range req.Messages {
		for _, text := range hostText(m) {
			if !said[text] {
				said[text] = true
				out = append(out, text)
			}
		}
	}
	return strings.Join(out, "\n")
}
