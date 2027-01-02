package commands

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// recordsScript passes statements that hold quotes of their own.
func recordsScript(sql string) string {
	return "sqlite3 \"$db/records.db\" <<'SQL'\n" + sql + "\nSQL"
}

func (p *programHost) coordinatorRuns(t *testing.T, program string, request wire.CreateSessionRequest) *commandProgramSession {
	t.Helper()
	s := p.withClient(t, programModel(map[string]any{"command": program}), request, "")
	s.coordinates(t)
	return s
}

const (
	composesHotfix = `INSERT INTO workflow_compositions(template_id, params) VALUES ('hotfix-template', json_object('workflow_id', 'quick-fix'));`
	proposesHotfix = `INSERT INTO workflow_proposals(workflow_id, workflow_version) VALUES ('quick-fix', '1.0.0');`
	savesHotfix    = `INSERT INTO workflow_saves(workflow_id, workflow_version, trigger_label) VALUES ('quick-fix', '1.0.0', '/quick-fix');`
)

func (s *commandProgramSession) proposedWorkflow(t *testing.T) string {
	t.Helper()
	vars, err := s.h.Workflows.Manager.Blueprints.Scaffold.Store.GetVars(t.Context(), s.session)
	testutil.FailErr(t, "read the proposal", err)
	id, version, _ := runstate.ProposedWorkflow(vars)
	return strings.TrimSpace(id + " " + version)
}

// A composed workflow belongs to the chat and can be proposed in the same
// program without a question. Nothing starts, and no file is written.
func TestAProgramComposesAndProposesAWorkflow(t *testing.T) {
	p := newProgramHost(t)
	s := p.coordinatorRuns(t, recordsScript(composesHotfix+"\n"+proposesHotfix+"\nSELECT id, version FROM workflows WHERE source = 'composed';"), wire.CreateSessionRequest{})
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))

	if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != "quick-fix|1.0.0\n" {
		t.Fatalf("read %q (%+v): %s", got.Stdout, got, s.toolText(t))
	}
	if got := s.proposedWorkflow(t); got != "quick-fix 1.0.0" {
		t.Errorf("proposed %q", got)
	}
	run, err := s.h.Workflows.Manager.Store.Runs.ActiveBySession(t.Context(), s.session)
	testutil.FailErr(t, "active run", err)
	if run == nil || run.WorkflowID == "quick-fix" {
		t.Errorf("the chat runs %+v", run)
	}
	if got := savedWorkflows(t, s.dir); len(got) != 0 {
		t.Errorf("wrote %v", got)
	}
}

// A composition that is only checked, and one that is refused, leave the chat
// without a workflow. A workflow that the chat does not have is not proposed.
func TestAProgramKeepsNoWorkflowItOnlyChecksOrMayNotCompose(t *testing.T) {
	p := newProgramHost(t)
	s := p.coordinatorRuns(t, "true", wire.CreateSessionRequest{})
	for name, c := range map[string]struct{ sql, says string }{
		"checked":     {`INSERT INTO workflow_compositions(template_id, params, check_only) VALUES ('hotfix-template', json_object('workflow_id', 'quick-fix'), 1);`, "quick-fix@1.0.0"},
		"two sources": {`INSERT INTO workflow_compositions(template_id, manifest) VALUES ('hotfix-template', 'id: quick-fix');`, policycode.WorkflowCompositionInvalid.String()},
		"not here":    {proposesHotfix, policycode.WorkflowCompositionInvalid.String()},
	} {
		if got := s.runs(t, p, recordsScript(c.sql)); !strings.Contains(got, c.says) {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := s.column(t, `SELECT workflow_id FROM session_workflows WHERE session_id = ?`); len(got) != 0 {
		t.Errorf("the chat keeps %v", got)
	}
	if got := s.proposedWorkflow(t); got != "" {
		t.Errorf("proposed %q", got)
	}
}

func savedWorkflows(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, ".paintedwolf", "workflows", "*", "*"))
	testutil.FailErr(t, "list the project's workflows", err)
	return files
}

// Saving writes a file of the project, so the person reads it on the approval
// and decides once. Declined, the workflow stays in the chat.
func TestSavingAWorkflowAsksWithItsContent(t *testing.T) {
	p := newProgramHost(t)
	for _, approve := range []bool{true, false} {
		name := "declined"
		if approve {
			name = "approved"
		}
		t.Run(name, func(t *testing.T) {
			s := p.coordinatorRuns(t, recordsScript(composesHotfix+"\n"+savesHotfix), wire.CreateSessionRequest{})
			card, done := s.promptUntilApproval(t)
			if got := savedWorkflows(t, s.dir); len(got) != 0 {
				t.Errorf("wrote %v before the approval", got)
			}
			if n := s.toolApprovals(t); n != 1 {
				t.Errorf("one save asks %d times", n)
			}
			shown := cardText(t, card)
			for _, want := range []string{"quick-fix", ".paintedwolf/workflows/", "Building the fix"} {
				if !strings.Contains(shown, want) {
					t.Errorf("the approval does not show %q: %s", want, shown)
				}
			}
			if approve {
				approveCard(t, s, card)
			} else {
				declineCard(t, s, card)
			}
			testutil.FailErr(t, "prompt", <-done)

			saved := savedWorkflows(t, s.dir)
			if (len(saved) == 1) != approve {
				t.Fatalf("saved %v: %s", saved, s.toolText(t))
			}
			if approve {
				raw, err := os.ReadFile(saved[0])
				testutil.FailErr(t, "read the saved workflow", err)
				if !strings.Contains(string(raw), "id: quick-fix") {
					t.Errorf("saved %s", raw)
				}
			}
			if drafts := s.column(t, `SELECT workflow_id FROM session_workflows WHERE session_id = ?`); (len(drafts) == 1) == approve {
				t.Errorf("the chat keeps %v", drafts)
			}
		})
	}
}

// A save beside another change is refused before anybody is asked, and no file
// is written.
func TestASaveBesideAnotherChangeWritesNothing(t *testing.T) {
	p := newProgramHost(t)
	s := p.coordinatorRuns(t, recordsScript("BEGIN;\n"+composesHotfix+"\n"+savesHotfix+"\nCOMMIT;"), wire.CreateSessionRequest{})
	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	if got := s.toolText(t); !strings.Contains(got, policycode.RecordChangeNotAlone.String()) {
		t.Errorf("the refusal: %s", got)
	}
	if got := savedWorkflows(t, s.dir); len(got) != 0 {
		t.Errorf("wrote %v", got)
	}
}

// startsWorkflow starts the newest version of a workflow as the person does, and
// puts the run in the phase if one is named.
func (s *commandProgramSession) startsWorkflow(t *testing.T, workflow, phase string) *wire.WorkflowRun {
	t.Helper()
	runs := s.h.Workflows.Manager
	var version string
	for _, m := range runs.Resolver.Overlay.List() {
		if m.ID == workflow && !m.Retired {
			version = m.Version
		}
	}
	run, err := runs.Starts.StartHuman(s.h.OwnerCtx(t, t.Context()), s.session, wire.StartWorkflowRunRequest{WorkflowID: workflow, WorkflowVersion: version})
	testutil.FailErr(t, "start the workflow", err)
	if phase != "" {
		_, err = s.h.DB.ExecContext(t.Context(), `UPDATE workflow_runs SET current_phase = ? WHERE id = ?`, phase, run.ID)
		testutil.FailErr(t, "put the run in the phase "+phase, err)
	}
	return run
}

// One program plans the legs, leaves the planning phase and reads where the run
// is. An exit that is not open changes nothing and names the open one.
func TestAProgramPlansLegsAndLeavesThePhase(t *testing.T) {
	const legs = `INSERT INTO fanout_legs(agent_type, subject, prompt, done_when) VALUES
  ('path-explorer', 'Packages', 'List the top-level packages', json_array('Every package is named')),
  ('path-explorer', 'Tests', 'Find the test''s entry points', json_array('Every entry point is named'));`
	p := newProgramHost(t)
	for _, c := range []struct{ name, program, phase, says string }{
		{name: "next", program: legs + "\nINSERT INTO phase_exits(transition_id) VALUES ('next');", phase: "execute", says: "the workflow is now in the phase execute"},
		{name: "unplanned", program: "INSERT INTO phase_exits(transition_id) VALUES ('next');", phase: "plan", says: policycode.WorkflowTransitionNotArmed.String()},
	} {
		t.Run(c.name, func(t *testing.T) {
			posture := wire.SessionPostureOrchestrate
			s := p.coordinatorRuns(t, recordsScript(c.program), wire.CreateSessionRequest{Posture: posture})
			run := s.startsWorkflow(t, "recon-pack", "")
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))

			got := s.toolText(t)
			if !strings.Contains(got, c.says) {
				t.Errorf("the result does not say %q: %s", c.says, got)
			}
			if c.name == "unplanned" && !strings.Contains(got, "in phase `plan`") {
				t.Errorf("the refusal does not name phase plan: %s", got)
			}
			now, err := s.h.Workflows.Manager.Store.Runs.Get(t.Context(), run.ID)
			testutil.FailErr(t, "read the run", err)
			if now.CurrentPhase != c.phase {
				t.Errorf("phase %s, want %s: %s", now.CurrentPhase, c.phase, s.toolText(t))
			}
			if got := s.startedWorkers(t); len(got) != 0 {
				t.Errorf("a plan started %v", got)
			}
		})
	}
}

// switchingModel answers each prompt with what the test sets next.
type switchingModel struct{ modelcall.LLMClient }

// unofferedToolModel calls one retired tool even though it is not offered in
// req.Tools, then finishes with follow-up text once the refusal arrives.
type unofferedToolModel struct {
	call   wire.ToolCall
	called bool
}

func (m *unofferedToolModel) Complete(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if !m.called {
		m.called = true
		return &modelcall.Completion{ToolCalls: []wire.ToolCall{m.call}}, nil
	}
	return &modelcall.Completion{Content: "Refused."}, nil
}

func (m *unofferedToolModel) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	comp, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: comp.Content, ToolCalls: comp.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

// A run on a sealed definition reads instructions that name removed tools. Each
// such call is refused with the statement that does its work, and the run goes
// on with that statement as it is offered.
func TestWorkflowRunOnASealedDefinitionGoesOnWithTheOfferedStatements(t *testing.T) {
	model := &switchingModel{}
	p := newProgramHost(t)
	s := p.withClient(t, model, wire.CreateSessionRequest{Posture: wire.SessionPostureOrchestrate}, "")
	s.coordinates(t)
	runs := s.h.Workflows.Manager
	run := s.startsWorkflow(t, "recon-pack", "")
	// Nobody can start a sealed version any more, so the run becomes what an
	// older release stored: its version, and its own copy of the definition.
	sealed, err := runs.Resolver.Overlay.Get("recon-pack", "1.0.0")
	testutil.FailErr(t, "read the sealed definition", err)
	stored, err := workflowdef.EncodeRunManifest(sealed)
	testutil.FailErr(t, "encode the sealed definition", err)
	_, err = s.h.DB.ExecContext(t.Context(), `UPDATE workflow_runs SET workflow_version = ? WHERE id = ?`, sealed.Version, run.ID)
	testutil.FailErr(t, "put the run on the sealed definition", err)
	_, err = s.h.DB.ExecContext(t.Context(), `UPDATE workflow_run_manifests SET manifest_yaml = ? WHERE run_id = ?`, stored, run.ID)
	testutil.FailErr(t, "store the sealed definition with the run", err)

	for i, step := range []struct {
		tool, from, phase string
		args              map[string]any
	}{
		{"fanout_plan", "plan", "plan", map[string]any{"rationale": "Two separate areas", "legs": []any{
			map[string]any{"agent_type": "path-explorer", "subject": "Packages", "prompt": "List the top-level packages"},
			map[string]any{"agent_type": "path-explorer", "subject": "Tests", "prompt": "Find the test's entry points"},
		}}},
		{"workflow_advance", "plan", "execute", map[string]any{}},
		// Transitioning to report delivers the turn's reply, which satisfies the
		// report gate and finishes the archived run in done.
		{"workflow_transition", "reconcile", "done", map[string]any{"transition_id": "report"}},
	} {
		_, err := s.h.DB.ExecContext(t.Context(), `UPDATE workflow_runs SET current_phase = ? WHERE id = ?`, step.from, run.ID)
		testutil.FailErr(t, "put the run in the phase "+step.from, err)
		old, now := fmt.Sprintf("old-%d", i), fmt.Sprintf("now-%d", i)
		model.LLMClient = &unofferedToolModel{call: wire.ToolCall{ID: old, Name: step.tool, Args: step.args}}
		testutil.FailErr(t, "call "+step.tool, s.prompt(t.Context()))
		refusal := s.toolTextOf(t, old)
		_, rest, _ := strings.Cut(refusal, "````sh\n")
		statement, _, offered := strings.Cut(rest, "\n````")
		if !offered || !strings.Contains(refusal, policycode.ToolNotOffered.String()) {
			t.Fatalf("%s offers no statement: %s", step.tool, refusal)
		}
		model.LLMClient = programModelCall(now, map[string]any{"command": strings.TrimSpace(statement)})
		testutil.FailErr(t, "run the statement for "+step.tool, s.prompt(t.Context()))
		got, err := runs.Store.Runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "read the run", err)
		if got.CurrentPhase != step.phase {
			t.Fatalf("after %s the phase is %s, want %s: %s", step.tool, got.CurrentPhase, step.phase, s.toolTextOf(t, now))
		}
	}
}

// blueprint writes a Blueprint with one piece of work, which the person may have
// approved, and returns its path.
func (s *commandProgramSession) blueprint(t *testing.T, approved bool) string {
	t.Helper()
	const content = "# Plan\n\n<!-- lycaon:tasks [\n  {\"id\":\"first\",\"title\":\"Edit the notes\",\"files\":[\"notes.txt\"]}\n] -->\n"
	path := blueprint.ConventionPath("notes.md")
	abs := filepath.Join(s.dir, filepath.FromSlash(path))
	testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write the Blueprint", os.WriteFile(abs, []byte(content), 0o600))
	if approved {
		_, err := s.h.DB.ExecContext(t.Context(), `INSERT INTO blueprint_approvals
			(project_id, path, content_digest, workflow_revision, status, approved_at, approved_via, approved_by_person_id, session_id)
			VALUES (?, ?, ?, 0, 'approved', ?, 'chat', (SELECT id FROM people WHERE role = 'owner'), ?)`,
			s.project, path, blueprint.ContentDigest(content), timelayout.Format(time.Now().UTC()), s.session)
		testutil.FailErr(t, "approve the Blueprint", err)
	}
	return path
}

// A plan from an approved Blueprint names its work and starts no worker. A
// Blueprint that nobody approved plans nothing.
func TestAProgramPlansWorkersFromABlueprint(t *testing.T) {
	path := blueprint.ConventionPath("notes.md")
	p := newProgramHost(t)
	for _, approved := range []bool{true, false} {
		name := "draft"
		if approved {
			name = "approved"
		}
		t.Run(name, func(t *testing.T) {
			s := p.coordinatorRuns(t, recordsScript("INSERT INTO blueprint_plans(blueprint_path) VALUES ('"+path+"');"), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild})
			s.blueprint(t, approved)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))

			says := "workers are planned and none has started: first"
			if !approved {
				says = "plan_not_approved"
			}
			if got := s.toolText(t); !strings.Contains(got, says) {
				t.Errorf("the result does not say %q: %s", says, got)
			}
			if got := s.column(t, `SELECT id FROM worker_jobs WHERE parent_session_id = ?`); len(got) != 0 {
				t.Errorf("a plan started jobs %v", got)
			}
			var wantPlanned []string
			if approved {
				wantPlanned = []string{"first"}
			}
			if got := s.startedWorkers(t); !slices.Equal(got, wantPlanned) {
				t.Errorf("planned workers %v, want %v", got, wantPlanned)
			}
		})
	}
}
