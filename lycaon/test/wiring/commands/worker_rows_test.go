package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// insertsWorkers is a program that starts the named workers in one commit.
func insertsWorkers(agent, scope string, names ...string) string {
	var sql strings.Builder
	sql.WriteString("BEGIN; ")
	for _, name := range names {
		fmt.Fprintf(&sql, `INSERT INTO workers(name, agent_type, brief, scope) VALUES ('%s', '%s', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '%s'); `, name, agent, strings.ReplaceAll(scope, `"`, `\"`))
	}
	return `sqlite3 "$db/records.db" "` + sql.String() + `COMMIT"`
}

// startsWorkers starts a coordinator session whose program starts workers,
// oriented as its first turn leaves it.
func (p *programHost) startsWorkers(t *testing.T, program string, request wire.CreateSessionRequest, rules string) *commandProgramSession {
	t.Helper()
	s := p.withClient(t, programModel(map[string]any{"command": program}), request, rules)
	s.coordinates(t)
	// An Ask session has no workflow to hold a plan or an orientation.
	if request.Mode == nil {
		s.h.SeedProgress(t, t.Context(), s.session)
		testutil.FailErr(t, "orient", s.h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), s.session, "program-orient"))
	}
	return s
}

// coordinates makes the session a coordinator, which has the tools for workers
// and the plan. The default implementer has neither, nor their rows.
func (s *commandProgramSession) coordinates(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "set agent type", s.h.Sessions.Manager.Chats.SetAgentType(t.Context(), s.session, orchestration.ProfileCoordinator))
}

const readScope = `{"mode":"read"}`

// startedWorkers names the session's workers in the order they were started.
func (s *commandProgramSession) startedWorkers(t *testing.T) []string {
	t.Helper()
	return s.column(t, `SELECT name FROM workers WHERE session_id = ? ORDER BY rowid`)
}

func (s *commandProgramSession) column(t *testing.T, query string) []string {
	t.Helper()
	rows, err := s.h.DB.QueryContext(t.Context(), query, s.session)
	testutil.FailErr(t, query, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cell string
		testutil.FailErr(t, "scan", rows.Scan(&cell))
		out = append(out, cell)
	}
	testutil.FailErr(t, "rows", rows.Err())
	return out
}

func (s *commandProgramSession) toolApprovals(t *testing.T) int {
	t.Helper()
	pending, err := s.h.Sessions.Checkpoints.ListPending(t.Context(), s.session, nil)
	testutil.FailErr(t, "list pending approvals", err)
	return len(pending)
}

const askForTask = "  - category: tool\n    pattern: task\n    effect: ask\n"

// The rules for the task tool judge the rows that start workers. One commit is
// one approval, which starts all of its workers or none, and names itself in
// the record of the commit.
func TestRowsThatStartWorkersAskAsOneTaskApproval(t *testing.T) {
	p := newProgramHost(t)
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprintf("approved=%t", approve), func(t *testing.T) {
			s := p.startsWorkers(t, insertsWorkers("path-explorer", readScope, "one", "two"), wire.CreateSessionRequest{}, askForTask)
			checkpoint, done := s.promptUntilApproval(t)
			if got := s.startedWorkers(t); len(got) != 0 {
				t.Errorf("started %v before the approval", got)
			}
			if n := s.toolApprovals(t); n != 1 {
				t.Errorf("one commit asks %d times", n)
			}
			decide := declineCard
			var workers, approvals []string
			if approve {
				decide, workers, approvals = approveCard, []string{"one", "two"}, []string{checkpoint.ID}
			}
			decide(t, s, checkpoint)
			testutil.FailErr(t, "prompt", <-done)

			if got := s.startedWorkers(t); !slices.Equal(got, workers) {
				t.Errorf("started %v, want %v", got, workers)
			}
			if got := s.column(t, `SELECT approval_id FROM record_commits WHERE session_id = ?`); !slices.Equal(got, approvals) {
				t.Errorf("commits name approvals %v, want %v", got, approvals)
			}
		})
	}
}

// Without a question the rows follow the same rules: an allowed start records
// no approval, a denied one starts nothing, and starts earlier in the same
// commit count toward the limit of running workers.
func TestRowsThatStartWorkersFollowTheTaskRules(t *testing.T) {
	p := newProgramHost(t)
	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprintf("worker-%d", i)
	}
	const allow = "  - category: tool\n    pattern: task\n    effect: allow\n"
	for _, c := range []struct {
		name, program, rules string
		request              wire.CreateSessionRequest
		want                 []string
		code                 string
	}{
		{name: "allowed", program: insertsWorkers("path-explorer", readScope, "one", "two"), rules: allow, want: []string{"one", "two"}},
		{name: "denied", program: insertsWorkers("path-explorer", readScope, "one"), rules: "  - category: tool\n    pattern: task\n    effect: deny\n", code: policycode.ApprovalRuleDenied.String()},
		{name: "past the limit", program: insertsWorkers("path-explorer", readScope, many...), rules: allow, code: policycode.CoordinatorWorkerInFlight.String()},
		{name: "writer in Ask", program: insertsWorkers("implementer", `{"mode":"write","paths":["notes.txt"]}`, "one"), rules: allow, request: wire.CreateSessionRequest{Mode: new(wire.SessionModeAsk)}, code: policycode.SessionAskModeActive.String()},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := p.startsWorkers(t, c.program, c.request, c.rules)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.startedWorkers(t); !slices.Equal(got, c.want) {
				t.Errorf("started %v, want %v: %s", got, c.want, s.toolText(t))
			}
			if got := s.toolText(t); !strings.Contains(got, c.code) {
				t.Errorf("result does not carry %s: %s", c.code, got)
			}
			if got := s.column(t, `SELECT approval_id FROM record_commits WHERE session_id = ? AND approval_id != ''`); len(got) != 0 {
				t.Errorf("commits name approvals %v that nobody gave", got)
			}
		})
	}
}

// An editor action has a profile without the tools for workers and the plan, so
// its rows change neither, also not those of the same chat.
func TestAnEditorActionWritesNoWorkersAndNoPlan(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, insertsWorkers("path-explorer", readScope, "one"), wire.CreateSessionRequest{},
		"  - category: tool\n    pattern: task\n    effect: allow\n  - category: tool\n    pattern: worker_cancel\n    effect: allow\n")
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	if got := s.startedWorkers(t); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("the chat itself started %v: %s", got, s.toolText(t))
	}

	boundary, ok := editorturn.PresetBoundaryFor(wire.EditorActionPresetEditFile)
	if !ok {
		t.Fatal("the edit action has no boundary")
	}
	for id, program := range map[string]string{
		"start": insertsWorkers("path-explorer", readScope, "two"),
		"stop":  recordsProgram("UPDATE workers SET stop = 'requested' WHERE name = 'one'"),
		"plan":  recordsProgram("INSERT INTO plan(label) VALUES ('from the editor')"),
		"done":  recordsProgram("UPDATE plan SET state = 'done' WHERE id = 1"),
		"check": recordsProgram("INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected) VALUES (1, 'suite', 'source_tree', 'tree', '1', './...', 'pass')"),
	} {
		p.models.use(s.session, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
			Pattern:      "edit with " + id,
			ToolCalls:    []llm.MockToolCall{{ID: id, Name: "command", Args: map[string]any{"command": program}}},
			FollowUpText: "Done.",
		}}}))
		_, err := s.h.Sessions.Manager.Submissions.Input(t.Context(), s.session, promptinput.Input{
			TurnKind: turnkind.User, Text: "edit with " + id, ToolProfile: boundary.ToolProfile, WritePinGlobs: boundary.WritePins("notes.txt"),
		})
		testutil.FailErr(t, id, err)
		if got := s.toolTextOf(t, id); !strings.Contains(got, policycode.CommandRecordsReadOnly.String()) {
			t.Errorf("%s is not refused: %s", id, got)
		}
	}
	if got := s.startedWorkers(t); !slices.Equal(got, []string{"one"}) {
		t.Errorf("workers = %v, want only the one that the chat started", got)
	}
	if got := s.plan(t); !slices.Equal(got, []string{seededPlan}) {
		t.Errorf("plan = %v, want the chat's own", got)
	}
}

// What the person changes while the card is open holds for the start that they
// then approve.
func TestAnApprovedStartFollowsWhatChangedWhileItsCardWasOpen(t *testing.T) {
	p := newProgramHost(t)
	for name, c := range map[string]struct {
		change func(*testing.T, *commandProgramSession)
		code   string
	}{
		"the project denies the tool": {
			change: func(t *testing.T, s *commandProgramSession) {
				testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(settingsoverlay.Dir(s.dir), settingsoverlay.BasenameRecordsOverlay), []byte("deny_tools: [task]\n"), 0o600))
			},
			code: policycode.CommandPlanInvalid.String(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := p.startsWorkers(t, insertsWorkers("implementer", `{"mode":"write","paths":["notes.txt"]}`, "one"), wire.CreateSessionRequest{}, askForTask)
			checkpoint, done := s.promptUntilApproval(t)
			c.change(t, s)
			approveCard(t, s, checkpoint)
			testutil.FailErr(t, "prompt", <-done)
			if got := s.startedWorkers(t); len(got) != 0 {
				t.Errorf("started %v", got)
			}
			if got := s.toolText(t); !strings.Contains(got, c.code) {
				t.Errorf("result does not carry %s: %s", c.code, got)
			}
		})
	}
}

// A commit is judged and prepared again by the folders that the project has then.
func TestAWaitingCommitSeesTheFoldersOfItsProject(t *testing.T) {
	s := newProgramHost(t).withClient(t, programModel(map[string]any{"command": "pwd"}), wire.CreateSessionRequest{}, "")
	registry := s.h.Server.Sources.Workspace.ProjectRegistry
	call := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: s.session, ProjectID: s.project}}
	folders := func() []string {
		t.Helper()
		var err error
		call, err = s.h.Sessions.Manager.ToolContext.Current(t.Context(), call)
		testutil.FailErr(t, "current context", err)
		var ids []string
		for _, root := range call.Source.Roots {
			ids = append(ids, root.ID)
		}
		return ids
	}
	before := folders()
	change, err := registry.AttachRoot(t.Context(), s.project, project.AttachRootParams{Path: t.TempDir(), Label: "second"})
	testutil.FailErr(t, "attach a folder", err)
	if got := folders(); len(got) != len(before)+1 || !slices.Contains(got, change.Added.ID) {
		t.Fatalf("folders %v after %s was attached to %v", got, change.Added.ID, before)
	}
	_, err = registry.DetachRoot(t.Context(), s.project, change.Added.ID)
	testutil.FailErr(t, "detach it", err)
	if got := folders(); !slices.Equal(got, before) {
		t.Fatalf("folders %v after the detachment, want %v", got, before)
	}
}

// Stopping the session while the approval waits starts nothing.
func TestStopDuringTheApprovalStartsNoWorker(t *testing.T) {
	p := newProgramHost(t)
	s := p.startsWorkers(t, insertsWorkers("path-explorer", readScope, "one"), wire.CreateSessionRequest{}, askForTask)
	_, done := s.promptUntilApproval(t)
	testutil.FailErr(t, "stop", s.h.Sessions.Manager.Stops.Abort(s.h.OwnerCtx(t, t.Context()), s.session, "stop"))
	<-done
	if got := s.startedWorkers(t); len(got) != 0 {
		t.Errorf("started %v after the stop", got)
	}
	if n := s.toolApprovals(t); n != 0 {
		t.Errorf("%d approvals wait after the stop", n)
	}
}

// toolText is what the program's call returned to the model.
func (s *commandProgramSession) toolText(t *testing.T) string {
	t.Helper()
	return s.toolTextOf(t, "program-1")
}

func (s *commandProgramSession) toolTextOf(t *testing.T, callID string) string {
	t.Helper()
	msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
	testutil.FailErr(t, "read transcript", err)
	for _, msg := range msgs {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == callID {
			return msg.ToolResult.Content
		}
	}
	t.Fatal("the program has no result")
	return ""
}

// A command that has read records may still stop a worker or change how far it
// runs ahead: neither value can carry what was read.
func TestACommandReadsRecordsAndThenStopsAWorker(t *testing.T) {
	const (
		reads  = `SELECT id FROM tasks; SELECT brief FROM workers; SELECT name, outcome FROM workers; `
		bounds = `UPDATE workers SET results_ahead = 3 WHERE name = 'helper'`
		stops  = `UPDATE workers SET stop = 'requested' WHERE name = 'helper'`
	)
	stopped := func(t *testing.T, s *commandProgramSession, result string) {
		t.Helper()
		if got := s.column(t, `SELECT results_ahead || ' ' || (stop_requested_at IS NOT NULL) FROM workers WHERE session_id = ?`); !slices.Equal(got, []string{"3 1"}) {
			t.Errorf("the worker is %v: %s", got, result)
		}
	}
	t.Run("shell", func(t *testing.T) {
		p := newProgramHost(t)
		s := p.startsWorkers(t, recordsProgram(reads+bounds+"; "+stops), wire.CreateSessionRequest{}, "")
		s.helper(t, false)
		testutil.FailErr(t, "prompt", s.prompt(t.Context()))
		stopped(t, s, s.toolText(t))
	})
	t.Run("python", func(t *testing.T) {
		run, _ := newSecretSinkRun(t)
		requirePythonHTTPRuntime(t, run)
		s := &commandProgramSession{h: run.h, session: run.session}
		s.coordinates(t)
		s.helper(t, false)
		results := runRecordSteps(t, run, recordScript(fmt.Sprintf(`import os, sqlite3
con = sqlite3.connect(os.environ["db"] + "/records.db")
for sql in %q.split(";")[:3]:
    con.execute(sql).fetchall()
for sql in (%q, %q):
    con.execute("BEGIN")
    con.execute(sql)
    con.execute("COMMIT")
`, reads, bounds, stops)))
		stopped(t, s, results[0].Content)
	})
}
