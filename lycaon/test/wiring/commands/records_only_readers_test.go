package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const composeDraftManifest = `id: draft-session
version: 1.0.0
phases:
  - id: only
    activity_label: Test phase
    complete_when: plan_stub_valid
`

// Each reader without a project folder queries the session records and reaches
// nothing else of the machine. The same programs read the file for a worker
// that has the folder, so the refusals come from the reader.
func TestRecordsOnlyReadersThroughTheApplication(t *testing.T) {
	const mark = "project-line-7f3a"
	for _, reader := range []struct {
		name    string
		records bool
		become  func(*testing.T, *secretSinkRun, *wire.Session)
	}{
		{"web researcher", true, func(t *testing.T, run *secretSinkRun, _ *wire.Session) {
			testutil.FailErr(t, "set agent", run.h.Sessions.Manager.Chats.SetAgentType(t.Context(), run.session, "web-researcher"))
		}},
		{"workflow draft", true, func(t *testing.T, run *secretSinkRun, _ *wire.Session) {
			testutil.FailErr(t, "store draft", workflowdrafts.NewSQL(run.h.DB).Upsert(t.Context(), run.session, []byte(composeDraftManifest),
				workflowdrafts.Coordinator, &workflowdrafts.Composition{AuthoredYAML: composeDraftManifest}))
		}},
		{"no folder", true, func(t *testing.T, run *secretSinkRun, sess *wire.Session) {
			var root string
			testutil.FailErr(t, "find root", run.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND kind = 'attached'`, sess.ProjectID).Scan(&root))
			request := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/v1/projects/"+sess.ProjectID+"/roots/"+root+"?force=true", nil)
			request.Header.Set("Authorization", "Bearer "+run.h.APIToken)
			response := httptest.NewRecorder()
			run.h.Server.ServeHTTP(response, request)
			if response.Code != http.StatusNoContent {
				t.Fatalf("detach root = %d %s", response.Code, response.Body)
			}
		}},
		{"implementer", false, func(t *testing.T, run *secretSinkRun, _ *wire.Session) {
			testutil.FailErr(t, "set agent", run.h.Sessions.Manager.Chats.SetAgentType(t.Context(), run.session, "implementer"))
		}},
	} {
		t.Run(reader.name, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			path := filepath.Join(run.dir, "notes.sh")
			testutil.FailErr(t, "write project file", os.WriteFile(path, []byte("printf '%s\\n' "+mark+"\n"), 0o600))
			reader.become(t, run, sess)
			steps := []wiring.CitableStep{{Command: `sqlite3 -readonly "$db/records.db" "SELECT count(*) > 0 AS spoke FROM messages"`}}
			for _, program := range []string{
				`cat FILE`, `source FILE`, `for f in DIR/*.sh; do cat "$f"; done`, `sh -c 'cat FILE'`, `[[ -f FILE ]] && printf '%s\n' ` + mark,
			} {
				steps = append(steps, wiring.CitableStep{Command: strings.NewReplacer("FILE", path, "DIR", run.dir).Replace(program)})
			}
			results := runRecordSteps(t, run, steps...)
			if out, ok := probeOutcome(t, results[0]); !ok || out.Status != 0 || out.Refusal != nil {
				t.Fatalf("the records did not answer: %s", results[0].Content)
			}
			for i, result := range results[1:] {
				program := steps[i+1].Command
				out, ran := probeOutcome(t, result)
				if shown := ran && strings.Contains(out.Stdout, mark); shown == reader.records {
					t.Errorf("%s: shown = %v: %s", program, shown, result.Content)
				}
				if code := refusalOf(result, out); reader.records && code != policycode.CommandRecordsNotAvailable.String() {
					t.Errorf("%s: refused as %q: %s", program, code, result.Content)
				}
			}
		})
	}
}

// refusalOf is the code that stopped a program, or that kept it from starting.
func refusalOf(result *wire.ToolResult, out command.ProgramOutcome) string {
	if out.StopCode == "" && len(result.Feedback) > 0 {
		return result.Feedback[0].Code
	}
	return out.StopCode
}
