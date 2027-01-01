package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	askForScan    = "  - category: tool\n    pattern: scan_pack\n    effect: ask\n"
	allowScan     = "  - category: tool\n    pattern: scan_pack\n    effect: allow\n"
	boundScans    = `SELECT scan_id FROM session_scan_bindings WHERE session_id = ?`
	startsSecrets = `INSERT INTO scan_requests(categories) VALUES (json_array('secret')); SELECT state FROM scan_requests`
	waitsForScan  = `wait "$db/records.db" "SELECT state, scan_ids, error FROM scan_requests WHERE state IN ('settled', 'failed') AND request_id = (SELECT request_id FROM scan_requests ORDER BY created_at DESC, request_id LIMIT 1)"`
)

type scannedSession struct {
	*commandProgramSession
	models *sessionModels
}

// scannedProject starts a coordinator session on a project with a secret, on a
// host with the bundled scanners.
func scannedProject(t *testing.T, rules string) scannedSession {
	t.Helper()
	models := newSessionModels()
	p := &programHost{h: wiring.BuildForTest(t, wiring.WithLLMClient(models), wiring.WithBundledScanners()), models: models}
	p.h.Start(t)
	s := p.withClientAt(t, security.ScanFixtureDir(t), programModel(map[string]any{"command": recordsProgram(startsSecrets)}), wire.CreateSessionRequest{}, rules)
	s.orientCoordinator(t, wire.CreateSessionRequest{})
	return scannedSession{s, models}
}

// runs gives the model one program to run and returns what it printed.
func (s scannedSession) runs(t *testing.T, id, program string) string {
	t.Helper()
	s.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern:      "now run " + id,
		ToolCalls:    []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}},
		FollowUpText: "Done.",
	}}}))
	_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "now run "+id)
	testutil.FailErr(t, "prompt "+id, err)
	out := s.outcome(t, id)
	if out.Status != 0 {
		t.Fatalf("%s exits %d: %s%s", program, out.Status, out.Stdout, out.Stderr)
	}
	return strings.TrimSpace(out.Stdout)
}

// A row starts a scan once it is approved, and its records carry everything an
// agent goes on with: when it has ended, which scans ran, what they found, and
// what a later scan changed.
func TestARowStartsAScanThatItsRecordsFollow(t *testing.T) {
	s := scannedProject(t, askForScan)
	checkpoint, done := s.promptUntilApproval(t)
	if got := s.column(t, boundScans); len(got) != 0 {
		t.Errorf("scans %v run before the approval", got)
	}
	approveCard(t, s.commandProgramSession, checkpoint)
	testutil.FailErr(t, "prompt", <-done)

	folder := ""
	for _, name := range strings.Fields(s.runs(t, "databases", `ls "$db"`)) {
		if strings.HasSuffix(name, ".db") && name != "records.db" {
			folder = `sqlite3 -readonly "$db/` + name + `" `
		}
	}
	scan := func(t *testing.T, id string) string {
		t.Helper()
		var fired struct {
			Rows [][]any `json:"rows"`
		}
		raw := s.runs(t, "wait-"+id, waitsForScan)
		testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &fired))
		if len(fired.Rows) != 1 || fired.Rows[0][0] != "settled" {
			t.Fatalf("the wait ends with %s", raw)
		}
		var scans []string
		testutil.FailErr(t, "decode scan_ids", json.Unmarshal([]byte(fmt.Sprint(fired.Rows[0][1])), &scans))
		if len(scans) != 1 {
			t.Fatalf("one scanner looks for secrets, and the request names %v", scans)
		}
		// The host scans changed files by itself, so the newest run can be another.
		if ran := s.runs(t, "runs-"+id, folder+`"SELECT state, coverage_state FROM scan_runs WHERE scan_id = '`+scans[0]+`'"`); ran != "complete|complete" {
			t.Fatalf("scan %s is %s", scans[0], ran)
		}
		return scans[0]
	}
	first := scan(t, "first")
	found := s.runs(t, "findings", folder+`"SELECT path FROM scan_findings WHERE scan_id = '`+first+`' AND state = 'open'"`)
	if !strings.Contains(found, "secrets.env") {
		t.Fatalf("findings name %q", found)
	}
	count := fmt.Sprint(len(strings.Split(found, "\n")))
	if got := s.runs(t, "groups", folder+`"SELECT sum(finding_count) FROM scan_groups WHERE scan_id = '`+first+`'"`); got != count {
		t.Errorf("groups count %s of %s findings", got, count)
	}
	if got := s.runs(t, "totals", folder+`"SELECT sum(finding_count) FROM scan_totals('`+first+`') WHERE is_subtotal = 0"`); got != count {
		t.Errorf("totals count %s of %s findings", got, count)
	}

	secrets := filepath.Join(s.dir, "secrets.env")
	testutil.FailErr(t, "remove the secret", os.WriteFile(secrets, []byte("# remediated\n"), 0o600))
	gittest.CommitAll(t, s.dir, "remove the secret")
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: s.dir, Kind: repochange.WorktreeChanged, Paths: []string{secrets}, Source: repochange.SourceMutation})
	// The card's recommended approval holds for the chat.
	s.runs(t, "another", recordsProgram(startsSecrets))
	second := scan(t, "second")
	if got := s.runs(t, "comparison", folder+`"SELECT DISTINCT change_kind FROM scan_comparison('`+second+`') WHERE path = 'secrets.env'"`); second == first || got != "resolved" {
		t.Errorf("the scan after the fix calls the secret %q", got)
	}
}

// A request that cannot be met starts nothing and names what to change.
func TestARowThatCannotScanStartsNothing(t *testing.T) {
	s := scannedProject(t, allowScan)
	for id, c := range map[string]struct{ values, code string }{
		"category":   {"(categories) VALUES (json_array('unheard-of'))", policycode.ScanPackCategoryInvalid.String()},
		"no-scanner": {"(categories) VALUES (json_array('lint'))", policycode.ScanPackNoHostEngine.String()},
		"no-list":    {"(categories) VALUES ('secret')", policycode.ToolArgsInvalid.String()},
	} {
		s.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
			Pattern:      "refuse " + id,
			ToolCalls:    []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": recordsProgram("INSERT INTO scan_requests" + c.values)}}},
			FollowUpText: "Done.",
		}}}))
		_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "refuse "+id)
		testutil.FailErr(t, "prompt", err)
		if got := s.toolTextOf(t, id); !strings.Contains(got, c.code) {
			t.Errorf("%s: result does not carry %s: %s", id, c.code, got)
		}
	}
	if got := s.column(t, `SELECT id FROM scan_requests WHERE session_id = ?`); len(got) != 0 {
		t.Errorf("refused requests %v are stored", got)
	}
}
