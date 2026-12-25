package workers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A rule that asks about coordination records puts each start and each
// instruction to the person once. The work this started runs to its end
// without another question, its automatic rounds and reads included. A refused
// call leaves nothing behind.
func TestACoordinationRuleAsksOnceForEachCall(t *testing.T) {
	const (
		none     = "rules: []\n"
		asking   = "rules:\n  - category: records\n    pattern: coordination\n    effect: ask\n"
		alsoTool = asking + "  - category: tool\n    pattern: task\n    effect: ask\n  - category: tool\n    pattern: instruct_worker\n    effect: ask\n"
		read     = `sqlite3 -readonly "$db/records.db" "SELECT name FROM workers"`
	)
	steps := []string{"start", "read with open work", "instruct", "read afterwards"}
	for name, tc := range map[string]struct {
		atStart, whileOpen string
		cards              []int
	}{
		"no rule":                {none, none, []int{0, 0, 0, 0}},
		"asks":                   {asking, asking, []int{1, 0, 1, 1}},
		"asks while work open":   {none, asking, []int{0, 0, 1, 1}},
		"a tool rule asks, too":  {alsoTool, alsoTool, []int{1, 0, 1, 1}},
		"no longer asks by then": {asking, none, []int{1, 0, 0, 0}},
	} {
		// The person says yes to every card, or no to the card of one step.
		for refused := -1; refused < len(steps); refused++ {
			if refused >= 0 && tc.cards[refused] == 0 {
				continue
			}
			answer := "yes"
			if refused >= 0 {
				answer = "no to " + steps[refused]
			}
			t.Run(name+"/"+answer, func(t *testing.T) {
				f := newAskedCoordinator(t)
				f.setRules(tc.atStart)
				f.scripts.Push("path-explorer", delivers("partial", "Read half."))
				f.scripts.Push("path-explorer", delivers("complete", "Read the rest."))

				task := wiring.TaskToolArgs("path-explorer", "Read main.go.")
				task["name"] = "reader"
				task["scope"] = map[string]any{"mode": "read"}
				f.step(steps[0], "task", task, tc.cards[0], refused != 0)
				if refused == 0 {
					if n := f.workerCount(); n != 0 {
						t.Fatalf("%d workers after a refused start", n)
					}
					return
				}

				f.setRules(tc.whileOpen)
				f.step(steps[1], "command", map[string]any{"command": read}, tc.cards[1], true)
				f.step(steps[2], "instruct_worker", map[string]any{"worker": "reader", "instructions": "Also read go.mod."}, tc.cards[2], refused != 2)
				instructions := 0
				messages, err := f.h.Workers.Records.Messages.History(f.ctx, f.actor, f.worker("reader").Worker.ID, 0, 100)
				testutil.FailErr(t, "read the worker's messages", err)
				for _, m := range messages {
					if m.Body == "Also read go.mod." {
						instructions++
					}
				}
				if want := map[bool]int{true: 0, false: 1}[refused == 2]; instructions != want {
					t.Fatalf("%d instructions reached the worker, want %d", instructions, want)
				}

				f.drain()
				rounds := f.worker("reader").Rounds
				if len(rounds) != 2 || rounds[1].SettledAt == "" {
					t.Fatalf("the partial round was not carried on by one automatic round: %+v", rounds)
				}
				if open := f.openCards(); len(open) != 0 {
					t.Fatalf("the automatic round raised %d cards", len(open))
				}
				f.step(steps[3], "command", map[string]any{"command": read}, tc.cards[3], refused != 3)
			})
		}
	}
}

// A workflow whose workers the host starts is started by the person, who has said
// yes with that: a rule that asks raises no card, and one that denies holds. The
// agent only proposes a workflow, and the one that the host attaches by itself
// starts no worker.
func TestThePersonsStartOfAWorkflowAnswersTheCoordinationRule(t *testing.T) {
	for effect, runs := range map[string]bool{"": true, "ask": true, "deny": false} {
		t.Run("rule="+effect, func(t *testing.T) {
			f := newAskedCoordinator(t, wiring.WithAutoCompleteLegs())
			if effect != "" {
				f.setRules("rules:\n  - category: records\n    pattern: coordination\n    effect: " + effect + "\n")
			}

			f.scripts.Push("coordinator", api.ToolCall{ID: uuid.NewString(), Name: "request_tools", Args: map[string]any{"need": "state_start"}})
			result := f.step("propose", "state_start", map[string]any{"workflow_id": "options", "workflow_version": "1.0.1"}, 0, true)
			if !slices.Contains(result.Codes, policycode.WorkflowStartRequiresHumanApproval.String()) {
				t.Fatalf("the agent's proposal: %+v", result)
			}
			if n := f.workerCount(); n != 0 {
				t.Fatalf("%d workers before the person started the workflow", n)
			}

			_, handled, err := f.h.Workflows.Manager.Slash.TrySlashPrompt(f.ctx, f.sess.ID, "/options pick postgres over sqlite", "")
			testutil.FailErr(t, "start the workflow", err)
			if !handled {
				t.Fatal("the person's start is not taken")
			}
			run, err := f.h.Workflows.Manager.Store.Runs.ActiveBySession(f.ctx, f.sess.ID)
			testutil.FailErr(t, "read the run", err)
			testutil.FailErr(t, "run the workflow's workers", f.h.Server.WaitForBackground(f.ctx))
			workers, err := f.h.Workers.Records.ByWorkflowRun(f.ctx, run.ID)
			testutil.FailErr(t, "read the workflow's workers", err)
			if len(workers) == 0 {
				t.Fatal("the workflow planned no worker")
			}
			for _, w := range workers {
				rounds, err := f.h.Workers.Records.Rounds(f.ctx, f.actor, w.ID)
				testutil.FailErr(t, "read the worker's rounds", err)
				if (len(rounds) > 0) != runs {
					t.Fatalf("worker %s has %d rounds", w.Name, len(rounds))
				}
			}
			if open := f.openCards(); len(open) != 0 {
				t.Fatalf("the person's start raised %d cards", len(open))
			}
		})
	}
}

type askedCoordinator struct{ *workerFlow }

// newAskedCoordinator is a worker flow whose approval rules hold.
func newAskedCoordinator(t *testing.T, opts ...wiring.Option) askedCoordinator {
	t.Helper()
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	h = wiring.BuildForTest(t, append(opts, wiring.WithLLMClient(scripts.Mock(&h)), wiring.WithoutCoordinatorLoop())...)
	off := false
	testutil.FailErr(t, "disable scanners", h.Boards.Snapshot.SecurityScanners.PutGlobal(settings.SecurityScannersUserOverlay{Enabled: &off}))
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "asked")
	testutil.FailErr(t, "create project overlay", os.MkdirAll(filepath.Join(dir, settingsoverlay.DirName()), 0o700))
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, ctx, sess.ID)
	h.SeedProgress(t, ctx, sess.ID)
	f := askedCoordinator{&workerFlow{
		t: t, h: h, scripts: scripts, sess: sess, dir: dir, ctx: ctx,
		actor: workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID},
		call:  h.CoordinatorToolContext(t, ctx, sess, dir),
	}}
	f.seed("main.go", "package main\n")
	return f
}

func (f askedCoordinator) setRules(body string) {
	f.t.Helper()
	testutil.FailErr(f.t, "write approval rules", os.WriteFile(filepath.Join(f.dir, settingsoverlay.DirName(), "approvals.yaml"), []byte(body), 0o600))
}

func (f askedCoordinator) openCards() []api.CheckpointEvent {
	f.t.Helper()
	kind := api.CheckpointKindToolApproval
	cards, err := f.h.Sessions.Checkpoints.ListPending(f.ctx, f.sess.ID, &kind)
	testutil.FailErr(f.t, "list cards", err)
	return cards
}

// answer allows the card's action once, or denies it.
func (f askedCoordinator) answer(card api.CheckpointEvent, allow bool) error {
	if !allow {
		_, err := f.h.Sessions.Checkpoints.ResolveCheckpoint(f.ctx, f.sess.ID, card.ID, api.CheckpointKindToolApproval, &hitl.DecisionResult{}, nil)
		return err
	}
	options := card.ToolApproval.Plan.Options
	once := slices.IndexFunc(options, func(o api.ApprovalOption) bool { return o.Rung == api.ApprovalOptionRungOnce && !o.Disabled })
	if once < 0 {
		return fmt.Errorf("the card offers nothing to allow once: %+v", options)
	}
	_, err := f.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(f.ctx, f.sess.ID, card.ID, options[once].ID)
	return err
}

// step has the coordinator make one call in a turn of its own, allows or denies
// every card, and holds the number of cards and the result to what is due.
// It returns the result.
func (f askedCoordinator) step(name, tool string, args map[string]any, wantCards int, allow bool) *api.ToolResult {
	f.t.Helper()
	call := api.ToolCall{ID: uuid.NewString(), Name: tool, Args: args}
	f.scripts.Push("coordinator", call)
	done := make(chan error, 1)
	go func() {
		_, err := f.h.Sessions.Manager.Submissions.Prompt(f.ctx, f.sess.ID, "Go on with the work.")
		done <- err
	}()
	answered := map[string]bool{}
	var turnErr error
	testutil.WaitFor(f.t, name+": the turn ends", func() bool {
		select {
		case turnErr = <-done:
			return true
		default:
		}
		for _, card := range f.openCards() {
			if answered[card.ID] {
				continue
			}
			answered[card.ID] = true
			if rules := card.ToolApproval.Plan.Presentation.ApprovalRules; tool != "command" && !slices.ContainsFunc(rules, func(rule api.ApprovalRuleCitation) bool {
				return rule.Category == string(settings.ApprovalCategoryRecords)
			}) {
				f.t.Errorf("%s: the card does not name the rule on records: %+v", name, rules)
			}
			testutil.FailErr(f.t, name+": answer the card", f.answer(card, allow))
		}
		return false
	})
	testutil.FailErr(f.t, name+": run the turn", turnErr)
	if len(answered) != wantCards {
		f.t.Fatalf("%s: %d cards, want %d", name, len(answered), wantCards)
	}
	messages, err := f.h.Store.Transcript.GetMessages(f.ctx, f.sess.ID)
	testutil.FailErr(f.t, "load transcript", err)
	for _, msg := range messages {
		if msg.ToolResult == nil || msg.ToolResult.ToolCallID != call.ID {
			continue
		}
		if tool == "command" {
			if out := f.h.SettledCommandOutcome(f.t, f.sess.ID, msg.ToolResult.Content); (out.Status == 0) != allow {
				f.t.Fatalf("%s: allowed = %v, ended with %+v", name, allow, out)
			}
			return msg.ToolResult
		}
		if refused := slices.Contains(msg.ToolResult.Codes, policycode.ApprovalDenied.String()); refused == allow {
			f.t.Fatalf("%s: allowed = %v, result %+v", name, allow, msg.ToolResult)
		}
		return msg.ToolResult
	}
	f.t.Fatalf("%s: the call has no result", name)
	return nil
}
