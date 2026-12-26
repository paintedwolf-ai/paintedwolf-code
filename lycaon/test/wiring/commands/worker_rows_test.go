package commands

import (
	"errors"
	"fmt"
	"net/http"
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
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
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
	testutil.FailErr(t, "set agent type", s.h.Sessions.Manager.Chats.SetAgentType(t.Context(), s.session, orchestration.ProfileCoordinator))
	// An Ask session has no workflow to hold a plan or an orientation.
	if request.Mode == nil {
		s.h.SeedProgress(t, t.Context(), s.session)
		testutil.FailErr(t, "orient", s.h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), s.session, "program-orient"))
	}
	return s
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

// An editor action has a profile without the tools for workers, so its rows
// neither start a worker nor stop one of the same chat.
func TestAnEditorActionWritesNoWorkers(t *testing.T) {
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
		"stop":  `sqlite3 "$db/records.db" "UPDATE workers SET stop = 'requested' WHERE name = 'one'"`,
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
}

// bindProgramWorktree gives the chat a worktree of its project's folder.
func bindProgramWorktree(t *testing.T, s *commandProgramSession) {
	t.Helper()
	recordsGit(t, s.dir, "init")
	recordsGit(t, s.dir, "add", "--force", ".")
	recordsGit(t, s.dir, "commit", "-m", "notes")
	repos := doJSON[wire.GitReposView](t, s.h, http.MethodGet, "/v1/projects/"+s.project+"/git/repos", nil, http.StatusOK)
	if len(repos.Repos) != 1 {
		t.Fatalf("repositories = %+v, want the project's folder", repos.Repos)
	}
	doJSON[wire.GitWorktreeView](t, s.h, http.MethodPut, "/v1/sessions/"+s.session+"/git-worktree",
		wire.GitWorktreeBindRequest{RepoID: repos.Repos[0].RepoID, Branch: "session/rows"}, http.StatusOK)
}

// startsWorkerLeg starts a worker child session linked to a running worker_jobs
// row so worker-leg record operations (such as path_reservations) are authorized.
func (p *programHost) startsWorkerLeg(t *testing.T, program string, rules string) *commandProgramSession {
	t.Helper()
	parent := p.withClient(t, programModel(map[string]any{"command": program}), wire.CreateSessionRequest{}, rules)
	parentSess, err := parent.h.Store.Sessions.Get(t.Context(), parent.session)
	testutil.FailErr(t, "load parent session", err)
	child, err := parent.h.Store.Sessions.CreateChild(t.Context(), parentSess, wire.SpawnChildRequest{
		AgentType: "implementer",
	})
	testutil.FailErr(t, "create child session", err)
	p.models.use(child.ID, programModel(map[string]any{"command": program}))
	jobID := "job-" + child.ID
	legID := "leg-" + child.ID
	_, err = parent.h.DB.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (
			id, project_id, workspace_path, leg_id, parent_session_id, child_session_id,
			agent_type, status, prompt, brief, files_json, scope_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, 'implementer', 'running', 'reserve', '{}', '[]', '{}', '2026-01-01T00:00:00Z')`,
		jobID, parent.project, parent.dir, legID, parent.session, child.ID)
	testutil.FailErr(t, "insert worker_jobs row", err)
	s := *parent
	s.session = child.ID
	s.jobID = jobID
	return &s
}

// What the person changes while the card is open holds for the commit that they
// then approve. Every record operation that the host serves and that stands for
// a tool has a case here.
func TestAnApprovedCommitFollowsWhatChangedWhileItsCardWasOpen(t *testing.T) {
	p := newProgramHost(t)
	const (
		started  = `SELECT name FROM workers WHERE session_id = ? ORDER BY rowid`
		stopped  = `SELECT name FROM workers WHERE session_id = ? AND stop_requested_at != '' ORDER BY rowid`
		reserved = `SELECT path FROM call_reservations WHERE agent = (SELECT id FROM worker_jobs WHERE child_session_id = ?) ORDER BY path`
		released = `SELECT 'one' WHERE NOT EXISTS (SELECT 1 FROM call_reservations WHERE agent = (SELECT id FROM worker_jobs WHERE child_session_id = ?) AND path = 'one')`
	)
	cases := map[string]struct {
		before, beforeTool, program, applied string
		workerLeg                            bool
	}{
		"workers.insert": {program: insertsWorkers("path-explorer", readScope, "one"), applied: started},
		"workers.stop": {
			before:     insertsWorkers("path-explorer", readScope, "one"),
			beforeTool: "task",
			program:    `sqlite3 "$db/records.db" "UPDATE workers SET stop = 'requested' WHERE name = 'one'"`, applied: stopped,
		},
		"path_reservations.reserve": {
			workerLeg: true,
			program:   `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('one')"`,
			applied:   reserved,
		},
		"path_reservations.release": {
			workerLeg:  true,
			before:     `sqlite3 "$db/records.db" "INSERT INTO path_reservations(path) VALUES ('one')"`,
			beforeTool: "handoff_reserve",
			program:    `sqlite3 "$db/records.db" "DELETE FROM path_reservations WHERE path = 'one'"`,
			applied:    released,
		},
	}
	for _, relation := range recordrelations.All() {
		if relation.Write == nil {
			continue
		}
		for _, op := range relation.Write.Operations {
			if len(op.ReleasedTools) == 0 || !p.h.Sessions.Records.Serves(op.Service) {
				continue
			}
			c, ok := cases[op.ID]
			if !ok {
				t.Errorf("%s stands for %v and has no case", op.ID, op.ReleasedTools)
				continue
			}
			rule := func(effect string) string {
				return "  - category: tool\n    pattern: " + op.ReleasedTools[0] + "\n    effect: " + effect + "\n"
			}
			for name, change := range map[string]struct {
				prepare func(*testing.T, *commandProgramSession)
				make    func(*testing.T, *commandProgramSession)
				refused bool
				code    string
			}{
				"nothing": {make: func(*testing.T, *commandProgramSession) {}},
				"a rule denies it": {
					make: func(t *testing.T, s *commandProgramSession) {
						testutil.FailErr(t, "write the rule", os.WriteFile(filepath.Join(settingsoverlay.Dir(s.dir), settingsoverlay.BasenameApprovals), []byte("rules:\n"+rule("deny")), 0o600))
					},
					refused: true, code: policycode.ApprovalRuleDenied.String(),
				},
				// This rule is about the records alone, so only the reach of the call shows it.
				"a rule denies the records": {
					make: func(t *testing.T, s *commandProgramSession) {
						records := "  - category: " + recordrelations.ApprovalCategory + "\n    pattern: " + string(relation.Kind) + "\n    effect: deny\n"
						testutil.FailErr(t, "write the rule", os.WriteFile(filepath.Join(settingsoverlay.Dir(s.dir), settingsoverlay.BasenameApprovals), []byte("rules:\n"+rule("ask")+records), 0o600))
					},
					refused: true, code: policycode.CommandPlanInvalid.String(),
				},
				// A folder of the project stays while its chat works, but the chat's worktree can go.
				"its worktree disappears": {
					prepare: bindProgramWorktree,
					make: func(t *testing.T, s *commandProgramSession) {
						binding, bound, err := s.h.Store.Sessions.GetWorktreeBinding(t.Context(), s.session)
						if err != nil || !bound {
							t.Fatalf("worktree binding: bound=%v err=%v", bound, err)
						}
						testutil.FailErr(t, "remove the worktree", os.RemoveAll(binding.WorktreePath))
					},
					refused: true,
				},
			} {
				t.Run(op.ID+"/"+name, func(t *testing.T) {
					rules, first, call := rule("ask"), c.program, "program-1"
					if c.before != "" {
						rules += "  - category: tool\n    pattern: " + c.beforeTool + "\n    effect: allow\n"
						first, call = c.before, "program-2"
					}
					var s *commandProgramSession
					if c.workerLeg {
						s = p.startsWorkerLeg(t, first, rules)
					} else {
						s = p.startsWorkers(t, first, wire.CreateSessionRequest{}, rules)
					}
					if change.prepare != nil {
						change.prepare(t, s)
					}
					if c.before != "" {
						testutil.FailErr(t, "prepare", s.prompt(t.Context()))
						p.models.use(s.session, programModelCall("program-2", map[string]any{"command": c.program}))
					}
					checkpoint, done := s.promptUntilApproval(t)
					change.make(t, s)
					approveCard(t, s, checkpoint)
					// Without its worktree the turn cannot go on after the refusal.
					if err := <-done; !errors.Is(err, sessionscope.ErrWorktreeStale) {
						testutil.FailErr(t, "prompt", err)
					}
					want, approvals := []string{"one"}, []string{checkpoint.ID}
					if change.refused {
						want, approvals = nil, nil
					}
					text := s.toolTextOf(t, call)
					if got := s.column(t, c.applied); !slices.Equal(got, want) {
						t.Errorf("applied to %v, want %v: %s", got, want, text)
					}
					if got := s.column(t, `SELECT approval_id FROM record_commits WHERE session_id = ? AND approval_id != ''`); !slices.Equal(got, approvals) {
						t.Errorf("commits name approvals %v, want %v", got, approvals)
					}
					if !strings.Contains(text, change.code) {
						t.Errorf("result does not carry %s: %s", change.code, text)
					}
					if n := s.toolApprovals(t); n != 0 {
						t.Errorf("%d approvals are still open", n)
					}
				})
			}
		}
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
