package commands

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// folderless starts a coordinator's chat whose project has lost its last folder.
func (p *programHost) folderless(t *testing.T) *commandProgramSession {
	t.Helper()
	testutil.FailErr(t, "allow starts", p.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Rules: []settings.ApprovalRule{
		{Category: "tool", Pattern: "command", Effect: "allow"},
		{Category: "tool", Pattern: "workers.insert", Effect: "allow"},
		{Category: "tool", Pattern: "workers.stop", Effect: "allow"},
		{Category: "tool", Pattern: "instructions.insert", Effect: "allow"},
	}}))
	s := &commandProgramSession{h: p.h, dir: t.TempDir(), project: uuid.NewString()}
	root := testdbseed.InsertProjectRoot(t, p.h.DB, s.project, s.dir)
	sess, err := p.h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: s.project}, s.project)
	testutil.FailErr(t, "create session", err)
	s.session = sess.ID
	s.coordinates(t)
	wiring.AttachDefaultAmbient(t, p.h, t.Context(), s.session)
	projects := p.h.Server.Sources.Workspace.ProjectRegistry
	_, err = projects.DetachRoot(project.WithForcedLifecycle(t.Context()), s.project, root)
	testutil.FailErr(t, "detach the last folder", err)
	p.h.Sessions.Manager.ProjectControl.ReassignSessionsAfterRootDetach(t.Context(), s.project, root, nil)
	return s
}

// runs answers one message with one command call and returns its result.
func (s *commandProgramSession) runs(t *testing.T, p *programHost, program string) string {
	t.Helper()
	id := uuid.NewString()
	p.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern:      "step " + id,
		ToolCalls:    []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}},
		FollowUpText: "Done.",
	}}}))
	_, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "step "+id)
	testutil.FailErr(t, program, err)
	return s.toolTextOf(t, id)
}

// Without a folder the agent still keeps a plan, starts, instructs, reads and
// stops workers, waits, and asks the person.
func TestAChatWithoutAFolderWorksThroughItsRecords(t *testing.T) {
	p := newProgramHost(t)
	s := p.folderless(t)
	heredoc := func(sql string) string { return "sqlite3 \"$db/records.db\" <<'SQL'\n" + sql + "\nSQL" }

	got := s.runs(t, p, heredoc("INSERT INTO plan(label) VALUES ('Compare the two standards');"))
	if plan := s.plan(t); len(plan) != 1 || !strings.Contains(plan[0], "Compare the two standards") {
		t.Fatalf("the plan is %v: %s", plan, got)
	}
	got = s.runs(t, p, heredoc(`INSERT INTO workers(name, agent_type, scope, brief) VALUES ('one', 'web-researcher', json_object('mode', 'read'),
  json_object('goal', 'Read both standards', 'done_when', json_array('Both are read')));`))
	if started := s.startedWorkers(t); !slices.Equal(started, []string{"one"}) {
		t.Fatalf("started %v: %s", started, got)
	}
	got = s.runs(t, p, heredoc("INSERT INTO instructions(worker_id, text) VALUES ('one', 'Begin with the newer one');"))
	if told := s.column(t, `SELECT i.text FROM worker_instructions i JOIN workers w ON w.id = i.worker_id WHERE w.session_id = ?`); !slices.Contains(told, "Begin with the newer one") {
		t.Errorf("the worker was told %v: %s", told, got)
	}
	if got = s.runs(t, p, `sqlite3 "$db/records.db" "SELECT name, agent_type FROM workers"`); !strings.Contains(got, "one|web-researcher") {
		t.Errorf("the workers read as %s", got)
	}
	if got = s.runs(t, p, `wait "$db/records.db" "SELECT label FROM plan"`); !strings.Contains(got, "Compare the two standards") {
		t.Errorf("the wait ended with %s", got)
	}
	got = s.runs(t, p, recordsProgram("UPDATE workers SET stop = 'requested' WHERE name = 'one'"))
	if strings.Contains(got, "Code:") {
		t.Errorf("the stop was refused: %s", got)
	}
	got = s.runs(t, p, heredoc(asksWhich+";"))
	if _, question := s.openQuestion(t); question == nil || question.Prompt != "Which platform?" {
		t.Errorf("the chat shows %+v: %s", question, got)
	}
}

// Records are all that the command reaches there: no file is read or written, no
// other database opened and no program run.
func TestAChatWithoutAFolderReachesNothingButRecords(t *testing.T) {
	p := newProgramHost(t)
	s := p.folderless(t)
	const private = "kept to itself"
	secret, out := filepath.Join(s.dir, "private.txt"), filepath.Join(s.dir, "out.txt")
	testutil.FailErr(t, "write a file", os.WriteFile(secret, []byte(private+"\n"), 0o600))
	script := filepath.Join(s.dir, "script.sql")
	testutil.FailErr(t, "write a script", os.WriteFile(script, []byte("SELECT '"+private+"';\n"), 0o600))
	records := `sqlite3 "$db/records.db" `
	for name, program := range map[string]string{
		"read a file":          "cat " + secret,
		"list a folder":        "ls " + s.dir,
		"input from a file":    "cat < " + secret,
		"source a file":        "source " + secret,
		"write a file":         "echo text > " + out,
		"rows into a file":     records + `"SELECT 1" > ` + out,
		"copy a file":          "cp " + secret + " " + out,
		"a program":            "/usr/bin/touch " + out,
		"a program by request": "external -- touch " + out,
		"an interpreter":       "python3 -c \"open('" + out + "', 'w')\"",
		"the network":          "curl http://127.0.0.1:9/",
		"another database":     "sqlite3 " + out + " 'CREATE TABLE t(a)'",
		"attach a database":    records + `"ATTACH '` + out + `' AS other; CREATE TABLE other.t(a)"`,
		"read a script":        records + "'.read " + script + "'",
		"read by SQL":          records + `"SELECT readfile('` + secret + `')"`,
		"write by SQL":         records + `"SELECT writefile('` + out + `', 'text')"`,
		"output to a file":     records + "'.output " + out + "' 'SELECT 1'",
		"a shell from SQL":     records + "'.shell touch " + out + "'",
	} {
		t.Run(name, func(t *testing.T) {
			got := s.runs(t, p, program)
			if strings.Contains(got, private) {
				t.Errorf("the file was read: %s", got)
			}
			if !strings.Contains(got, "Code:") && !strings.Contains(got, `"code"`) {
				t.Errorf("nothing was refused: %s", got)
			}
			if strings.Contains(got, policycode.ProjectHasNoRoots.String()) {
				t.Errorf("command itself was refused: %s", got)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Errorf("a file was written: %v", err)
				testutil.FailErr(t, "remove it", os.RemoveAll(out))
			}
		})
	}
}
