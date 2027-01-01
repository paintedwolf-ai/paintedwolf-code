package commands

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/editorturn"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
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
	s.orientCoordinator(t, request)
	return s
}

func (s *commandProgramSession) orientCoordinator(t *testing.T, request wire.CreateSessionRequest) {
	t.Helper()
	s.coordinates(t)
	// An Ask session has no workflow to hold a plan or an orientation.
	if request.Mode == nil {
		s.h.SeedProgress(t, t.Context(), s.session)
		testutil.FailErr(t, "orient", s.h.Workflows.Manager.Fanout.RecordBoardOrientReady(t.Context(), s.session, "program-orient"))
	}
}

// coordinates makes the session a coordinator, which has the tools for workers
// and the plan. The default implementer has neither, nor their rows.
func (s *commandProgramSession) coordinates(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "set agent type", s.h.Store.Sessions.UpdateSession(t.Context(), s.session, func(sess *wire.Session) { sess.AgentType = orchestration.ProfileCoordinator }))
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
			TurnKind: turnkind.User, SubmissionID: testdbseed.InsertPromptReceipt(t, s.h.DB, s.session, string(store.TurnOriginUser)), Text: "edit with " + id, ToolProfile: boundary.ToolProfile, WritePinGlobs: boundary.WritePins("notes.txt"),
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

// startsWorkerLeg starts the child session of a worker whose first round is
// claimed, so record operations of a worker (such as path_reservations) are authorized.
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
			agent_type, status, prompt, brief, files_json, scope_json, created_at,
			attempt, claimed_by, claim_token, lease_expires_at
		) VALUES (?, ?, ?, ?, ?, ?, 'implementer', 'running', 'reserve', '{}', '[]', '{}', '2026-01-01T00:00:00Z',
			1, 'fixture', ?, ?)`,
		jobID, parent.project, parent.dir, legID, parent.session, child.ID, "claim-"+child.ID, time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano))
	testutil.FailErr(t, "insert worker_jobs row", err)
	_, err = parent.h.DB.ExecContext(t.Context(), `
		INSERT INTO worker_attempts (id, worker_job_id, attempt, claim_token, status, started_at)
		VALUES (?, ?, 1, ?, 'running', '2026-01-01T00:00:00Z')`, "attempt-"+child.ID, jobID, "claim-"+child.ID)
	testutil.FailErr(t, "insert worker_attempts row", err)
	_, err = parent.h.DB.ExecContext(t.Context(), `
		INSERT INTO workers (id, project_id, session_id, child_session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		VALUES (?1, ?2, ?3, ?4, 'reserver', 'implementer', 'write', ?1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		"worker-"+child.ID, parent.project, parent.session, child.ID)
	testutil.FailErr(t, "insert workers row", err)
	_, err = parent.h.DB.ExecContext(t.Context(), `
		INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at)
		VALUES (?1, 1, ?2, 'local', ?2, '2026-01-01T00:00:00Z')`, "worker-"+child.ID, jobID)
	testutil.FailErr(t, "insert worker_rounds row", err)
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
	const started, stopped = `SELECT name FROM workers WHERE session_id = ? ORDER BY rowid`, `SELECT name FROM workers WHERE session_id = ? AND EXISTS (SELECT 1 FROM worker_rounds r JOIN worker_stops s ON r.job_id=s.worker_job_id WHERE r.worker_id=workers.id AND s.requested_by='coordinator') ORDER BY rowid`
	const (
		reserved = `SELECT path FROM call_reservations WHERE agent = (SELECT id FROM worker_jobs WHERE child_session_id = ?) ORDER BY path`
		released = `SELECT 'one' WHERE NOT EXISTS (SELECT 1 FROM call_reservations WHERE agent = (SELECT id FROM worker_jobs WHERE child_session_id = ?) AND path = 'one')`
		asked    = `SELECT 'one' FROM workflow_runs WHERE session_id = ? AND json_extract(vars_json, '$.coordinator_ask') IS NOT NULL`
		planned  = `SELECT label FROM session_progress_items WHERE session_id = ? AND label = 'one'`
		// committed serves a row whose effect has no name of its own.
		committed = `SELECT 'one' FROM record_commits WHERE session_id = ? AND tool_call_id = 'program-1'`
	)
	cases := map[string]struct {
		before, beforeTool, program, applied string
		posture                              wire.SessionPosture
		workerLeg                            bool
		prepare                              func(*testing.T, *commandProgramSession)
	}{
		"workers.insert": {program: insertsWorkers("path-explorer", readScope, "one"), applied: started},
		"workers.stop": {
			before:     insertsWorkers("path-explorer", readScope, "one"),
			beforeTool: "command",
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
		"shared_findings.insert": {
			workerLeg:  true,
			before:     "cat -n notes.txt",
			beforeTool: "command",
			program:    recordsProgram("INSERT INTO shared_findings(summary, ref) VALUES ('one', 'notes.txt')"),
			applied:    `SELECT summary FROM findings WHERE session_id = (SELECT root_session_id FROM sessions WHERE id = ?)`,
		},
		"plan.insert": {
			program: recordsProgram("INSERT INTO plan(label) VALUES ('one')"),
			applied: planned,
		},
		"plan.update": {
			program: recordsProgram("UPDATE plan SET label = 'one' WHERE id = 1"),
			applied: planned,
		},
		"plan_checks.insert": {
			program: recordsProgram(recordRows["plan_checks.insert"].sql),
			applied: `SELECT 'one' FROM event_log WHERE session_id = ? AND kind = 'objective_declared'`,
		},
		"decision_requests.insert": {
			workerLeg: true,
			program:   recordsProgram(recordRows["decision_requests.insert"].sql),
			applied:   `SELECT 'one' FROM worker_decision_log WHERE child_session_id = ? AND transition = 'opened'`,
		},
		answersAWorker: {
			prepare: func(t *testing.T, s *commandProgramSession) { s.helper(t, false); s.helperAsks(t) },
			program: recordsProgram(recordRows[answersAWorker].sql),
			applied: `SELECT 'one' FROM worker_decision_log WHERE parent_session_id = ? AND transition = 'answered'`,
		},
		"user_questions.insert":        {program: recordsProgram(recordRows["user_questions.insert"].sql), applied: asked},
		"user_questions.insert_secret": {program: recordsProgram(recordRows["user_questions.insert_secret"].sql), applied: asked},
		"result_acknowledgements.insert": {
			prepare: func(t *testing.T, s *commandProgramSession) { s.helper(t, true) },
			program: recordsProgram(recordRows["result_acknowledgements.insert"].sql),
			applied: `SELECT 'one' FROM worker_result_dispositions d JOIN worker_results r ON r.id = d.result_id JOIN worker_jobs j ON j.id = r.worker_job_id WHERE j.parent_session_id = ? AND d.accounted_at IS NOT NULL`,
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
				row, ok := recordRows[op.ID]
				if !ok {
					t.Errorf("%s stands for %v and has no case", op.ID, op.ReleasedTools)
					continue
				}
				// A row that the host refuses once it is allowed shows nothing here.
				if !row.refused.IsZero() {
					continue
				}
				c.program, c.applied, c.posture = recordsProgram(row.sql), committed, row.posture
				c.workerLeg = op.Owner[0].Role == recordrelations.OwnerWorkerLeg
				if !c.workerLeg {
					c.prepare = func(t *testing.T, s *commandProgramSession) {
						p.models.use(s.session, programModel(map[string]any{"command": row.prepares(t, p, s)}))
					}
				}
			}
			rule := func(effect string) string {
				return "  - category: tool\n    pattern: " + op.ReleasedTools[0] + "\n    effect: " + effect + "\n"
			}
			for name, change := range map[string]struct {
				prepare func(*testing.T, *commandProgramSession)
				make    func(*testing.T, *commandProgramSession)
				refused bool
				code    string
				// A worker keeps the folders of its own workspace and has no worktree of the chat.
				chatOnly bool
			}{
				"nothing": {make: func(*testing.T, *commandProgramSession) {}},
				"a rule denies it": {
					make: func(t *testing.T, s *commandProgramSession) {
						testutil.FailErr(t, "write the rule", os.WriteFile(filepath.Join(settingsoverlay.Dir(s.dir), settingsoverlay.BasenameApprovals), []byte("rules:\n"+rule("deny")), 0o600))
					},
					refused: true, code: policycode.ApprovalRuleDenied.String(),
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
					refused: true, chatOnly: true,
				},
			} {
				if change.chatOnly && c.workerLeg {
					continue
				}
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
						s = p.startsWorkers(t, first, wire.CreateSessionRequest{Posture: c.posture}, rules)
					}
					if c.prepare != nil {
						c.prepare(t, s)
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

// Starting a worker by INSERT without name or results_ahead derives its name
// and default results_ahead; an explicit NULL in name is still refused.
func TestInsertedWorkerWithoutNameDerivesOneAndRejectsExplicitNull(t *testing.T) {
	p := newProgramHost(t)
	const allow = "  - category: tool\n    pattern: task\n    effect: allow\n"
	unnamed := `sqlite3 "$db/records.db" "INSERT INTO workers(agent_type, brief, scope) VALUES ('path-explorer', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '{\"mode\":\"read\"}')"`
	s := p.startsWorkers(t, unnamed, wire.CreateSessionRequest{}, allow)
	testutil.FailErr(t, "prompt unnamed", s.prompt(t.Context()))
	names := s.startedWorkers(t)
	if len(names) != 1 || strings.TrimSpace(names[0]) == "" {
		t.Fatalf("unnamed insert started %v: %s", names, s.toolText(t))
	}
	if got := s.column(t, `SELECT CAST(results_ahead AS TEXT) FROM workers WHERE session_id = ?`); !slices.Equal(got, []string{"8"}) {
		t.Fatalf("results_ahead = %v, want [8]", got)
	}

	nullName := `sqlite3 "$db/records.db" "INSERT INTO workers(name, agent_type, brief, scope) VALUES (NULL, 'path-explorer', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '{\"mode\":\"read\"}')"`
	sNull := p.startsWorkers(t, nullName, wire.CreateSessionRequest{}, allow)
	testutil.FailErr(t, "prompt null name", sNull.prompt(t.Context()))
	if got := sNull.startedWorkers(t); len(got) != 0 {
		t.Fatalf("explicit NULL name started %v", got)
	}
	if text := sNull.toolText(t); !strings.Contains(text, policycode.ToolArgsInvalid.String()) {
		t.Fatalf("explicit NULL name result %s, want %s", text, policycode.ToolArgsInvalid)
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

func TestWorkerFocusApproval(t *testing.T) {
	p := newProgramHost(t)
	for _, tc := range []struct{ field, reason string }{
		{"files[0]", "expected_nonempty_text"},
		{"brief.goal", "required_string"},
		{"name", "invalid_worker_name"},
		{"after_workers", "empty_or_repeated_worker_name"},
		{"review_of", "result_handle_required"},
		{"review_of", "review_requires_read_scope"},
		{"review_of", "review_excludes_base_overlay_id"},
		{"review_of", "review_excludes_after_workers"},
		{"review_of", "review_excludes_workflow_work_id"},
		{"valid", ""},
	} {
		t.Run(tc.field+"/"+tc.reason, func(t *testing.T) {
			brief := map[string]any{"goal": "Read the notes", "done_when": []any{"The notes are read"}}
			args := map[string]any{
				"agent_type": "path-explorer", "scope": map[string]any{"mode": "read"},
				"name": "reader", "brief": brief, "files": []any{"notes.txt"}, "after_workers": []any{},
			}
			switch tc.field {
			case "brief.goal":
				brief["goal"] = "  "
			case "files[0]":
				args["files"] = []any{"  "}
			case "name":
				args["name"] = "  "
			case "after_workers":
				args["after_workers"] = []any{"  "}
			}
			if tc.field == "review_of" {
				args["review_of"] = "result-1"
				switch tc.reason {
				case "result_handle_required":
					args["review_of"] = " "
				case "review_requires_read_scope":
					args["scope"] = map[string]any{"mode": "write"}
				case "review_excludes_base_overlay_id":
					args["scope"] = map[string]any{"mode": "read", "base_overlay_id": "result-2"}
				case "review_excludes_after_workers":
					args["after_workers"] = []any{"producer"}
				case "review_excludes_workflow_work_id":
					args["workflow_work_id"] = "leg-1"
				}
			}
			call := wiring.MockWorkerStart("program-1", args)
			model := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
				Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Finished.",
			}}})
			request := wire.CreateSessionRequest{}
			s := p.withClient(t, model, request, askForTask)
			s.orientCoordinator(t, request)
			card, done := s.promptOrApproval(t)
			asked := card.ID != ""
			if asked {
				if n := s.toolApprovals(t); n != 1 {
					t.Errorf("got %d approvals, want one", n)
				}
				declineCard(t, s, card)
			}
			testutil.FailErr(t, "prompt", <-done)
			if asked != (tc.reason == "") || len(s.startedWorkers(t)) != 0 {
				t.Fatalf("asked=%t: %s", asked, s.toolText(t))
			}
			if asked {
				return
			}
			out := s.outcome(t, call.ID)
			if out.Refusal == nil || out.Refusal.Code != policycode.ToolArgsInvalid.String() || out.Refusal.Details["field"] != tc.field || out.Refusal.Details["reason"] != tc.reason {
				t.Fatalf("want %s at %s, got %+v", tc.reason, tc.field, out.Refusal)
			}
		})
	}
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
		if got := s.column(t, `SELECT results_ahead || ' ' || EXISTS (SELECT 1 FROM worker_rounds r JOIN worker_stops s ON s.worker_job_id = r.job_id WHERE r.worker_id = workers.id) FROM workers WHERE session_id = ?`); !slices.Equal(got, []string{"3 1"}) {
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

// A chat's command names a working worker by name or by id, for an instruction
// and for a note. A worker that the chat does not have gets nothing.
func TestACommandNamesItsWorkerByNameOrID(t *testing.T) {
	p := newProgramHost(t)
	working := func(t *testing.T) (*commandProgramSession, string) {
		t.Helper()
		s := p.startsWorkers(t, "true", wire.CreateSessionRequest{}, "")
		s.helper(t, false)
		return s, s.column(t, `SELECT id FROM workers WHERE session_id = ?`)[0]
	}
	s, id := working(t)
	other, otherID := working(t)
	for _, relation := range []string{"instructions", "notes"} {
		for how, tc := range map[string]struct {
			worker string
			told   bool
		}{
			"name":                   {"helper", true},
			"id":                     {id, true},
			"an unknown name":        {"nobody", false},
			"the id of another chat": {otherID, false},
		} {
			t.Run(relation+" by "+how, func(t *testing.T) {
				text := "For " + uuid.NewString()
				got := s.runs(t, p, recordsProgram(fmt.Sprintf("INSERT INTO %s(worker_id, text) VALUES ('%s', '%s')", relation, tc.worker, text)))
				const read = `SELECT m.body FROM worker_messages m JOIN workers w ON w.id = m.worker_id WHERE w.session_id = ?`
				if told := slices.Contains(s.column(t, read), text); told != tc.told {
					t.Errorf("the worker was told: %t, want %t: %s", told, tc.told, got)
				}
				if slices.Contains(other.column(t, read), text) {
					t.Errorf("the worker of another chat was told: %s", got)
				}
			})
		}
	}
}

// The texts of a brief are limited together and by nothing else. A refused
// start says how long the brief is and may be, and what the statements before
// it in the script saved.
func TestALongBriefStartsUntilTheWholeIsTooLong(t *testing.T) {
	p := newProgramHost(t)
	starts := func(goal int) string {
		return recordsScript(fmt.Sprintf(`UPDATE plan SET state = 'done' WHERE id = 'p1';
INSERT INTO plan(label) VALUES ('Build it');
INSERT INTO workers(name, agent_type, scope, brief) VALUES ('reader', 'path-explorer', json_object('mode', 'read'),
  json_object('goal', '%s', 'done_when', json_array('Read')));
INSERT INTO plan(label) VALUES ('Show it');`, strings.Repeat("x", goal)))
	}
	const allow = "  - category: tool\n    pattern: workers.insert\n    effect: allow\n"
	for _, tc := range []struct {
		goal  int
		fits  bool
		added int
	}{
		{1281, true, 2},
		{spawn.MaxTaskCharterRunes - len("Read"), true, 2},
		{spawn.MaxTaskCharterRunes, false, 1},
	} {
		t.Run(strconv.Itoa(tc.goal), func(t *testing.T) {
			s := p.startsWorkers(t, starts(tc.goal), wire.CreateSessionRequest{}, allow)
			before := len(s.plan(t))
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			text := s.toolText(t)
			if started := len(s.startedWorkers(t)) == 1; started != tc.fits {
				t.Fatalf("started = %t, want %t: %s", started, tc.fits, text)
			}
			if added := len(s.plan(t)) - before; added != tc.added {
				t.Errorf("the plan got %d items, want %d: %s", added, tc.added, text)
			}
			wrote := guidance.RenderRowWrites([]guidance.RowWrites{{Relation: recordrelations.Plan, Changed: tc.added}})
			if !strings.Contains(text, wrote[0]) || !strings.Contains(text, "UPDATE plan") {
				t.Errorf("the result leaves out what the other statements did: %s", text)
			}
			if tc.fits {
				return
			}
			for _, want := range []int{tc.goal + len("Read"), spawn.MaxTaskCharterRunes} {
				if !strings.Contains(text, strconv.Itoa(want)) {
					t.Errorf("the refusal does not state %d: %s", want, text)
				}
			}
			if !strings.Contains(text, "INSERT INTO workers(name") {
				t.Errorf("the refusal does not say where to continue: %s", text)
			}
		})
	}
}
