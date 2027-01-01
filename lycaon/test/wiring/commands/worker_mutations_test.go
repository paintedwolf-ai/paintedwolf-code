package commands

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The first stop covers only the instructions it saw. A second stop can
// suppress a later instruction even when the visible stop value is unchanged.
func TestWorkerStopWhileAnInstructionIsWaiting(t *testing.T) {
	p := newProgramHost(t)
	for _, tc := range []struct {
		name, effect, assignment, refusal, wantReason string
	}{
		{"denied repeat", "deny", "stop = 'requested', stop_reason = 'second'", policycode.ApprovalRuleDenied.String(), "first"},
		{"reason without stop", "allow", "stop_reason = 'second'", policycode.CommandPlanInvalid.String(), "first"},
		{"binary reason", "allow", "stop = 'requested', stop_reason = X'616263'", policycode.ToolArgsInvalid.String(), "first"},
		{"omitted reason", "allow", "stop = 'requested'", "", "first"},
		{"null reason", "allow", "stop = 'requested', stop_reason = NULL", "", ""},
		{"allowed repeat", "allow", "stop_reason = 'second', stop = 'requested'", "", "second"},
		{"same values", "allow", "stop = 'requested', stop_reason = 'first'", "", "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rules := "  - category: tool\n    pattern: task\n    effect: allow\n  - category: tool\n    pattern: worker_cancel\n    effect: " + tc.effect + "\n"
			s := p.startsWorkers(t, insertsWorkers("path-explorer", readScope, "one"), wire.CreateSessionRequest{}, rules)
			testutil.FailErr(t, "start worker", s.prompt(ctx))
			q, records := s.h.Workers.Queue, s.h.Workers.Records
			job, err := q.ClaimNext(ctx, worker.ClaimRequest{ProjectID: s.project, ExecutionTarget: wire.ExecutionTargetLocal, ClaimedBy: "worker"})
			testutil.FailErr(t, "claim worker", err)
			parent, err := s.h.Store.Sessions.Get(ctx, s.session)
			testutil.FailErr(t, "get parent", err)
			child, err := s.h.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: job.AgentType, Prompt: job.Prompt})
			testutil.FailErr(t, "create child", err)
			testutil.FailErr(t, "bind child", q.SetChildSessionID(ctx, job.ID, child.ID))
			coord := workerrecords.Actor{SessionID: s.session, Role: workerrecords.RoleCoordinator, PrincipalID: s.session}
			w, err := records.Resolve(ctx, coord, "one")
			testutil.FailErr(t, "resolve worker", err)
			id, err := records.RequestStop(ctx, coord, workerrecords.Op{ID: "first-stop-" + w.ID}, w.ID, "first", false)
			testutil.FailErr(t, "first stop", err)
			if id != job.ID {
				t.Fatalf("first stop reached %q, want %q", id, job.ID)
			}
			first, err := workerrecords.ReadJobStop(ctx, db.New(s.h.DB), job.ID)
			testutil.FailErr(t, "read first stop", err)
			sent, err := records.AppendMessage(ctx, coord, workerrecords.Op{ID: "continue-" + w.ID}, w.ID, workerrecords.MessageSpec{Body: "Read the next note."})
			testutil.FailErr(t, "instruct after first stop", err)
			if sent.Seq <= first.MessageSeq {
				t.Fatal("instruction did not follow the first stop")
			}
			program := `sqlite3 "$db/records.db" "UPDATE workers SET ` + tc.assignment + ` WHERE name = 'one'"`
			p.models.use(s.session, programModelCall("repeat", map[string]any{"command": program}))
			testutil.FailErr(t, "update the running worker", s.prompt(ctx))
			result := s.toolTextOf(t, "repeat")
			got, err := workerrecords.ReadJobStop(ctx, db.New(s.h.DB), job.ID)
			testutil.FailErr(t, "read stop after update", err)
			seq := sent.Seq
			if tc.refusal != "" {
				seq = first.MessageSeq
				if !strings.Contains(result, tc.refusal) {
					t.Errorf("missing refusal %s: %s", tc.refusal, result)
				}
			}
			if got.MessageSeq != seq || got.Reason != tc.wantReason {
				t.Errorf("stop = %d %q, want %d %q: %s", got.MessageSeq, got.Reason, seq, tc.wantReason, result)
			}
			p.models.use(s.session, programModelCall("read", map[string]any{"command": `sqlite3 -readonly "$db/records.db" "SELECT 'stop ' || stop || ', ' || COALESCE(stop_reason, 'no reason') FROM workers WHERE name = 'one'"`}))
			testutil.FailErr(t, "read the stopped worker", s.prompt(ctx))
			if read, want := s.toolTextOf(t, "read"), "stop requested, "+cmp.Or(tc.wantReason, "no reason"); !strings.Contains(read, want) {
				t.Errorf("the coordinator reads %s, want %q", read, want)
			}
			_, err = q.RequestClaimCancellation(ctx, job)
			testutil.FailErr(t, "fence first job", err)
			testutil.FailErr(t, "settle first job", q.FinishCanceled(ctx, job.ID, &wire.WorkerResult{
				Status: string(wire.WorkerStatusCanceled), Provenance: wire.WorkerResultProvenanceStopped,
			}))
			rounds, err := records.Rounds(ctx, coord, w.ID)
			testutil.FailErr(t, "read rounds", err)
			if tc.refusal == "" {
				if len(rounds) != 1 || rounds[0].NextRound != 0 {
					t.Errorf("second stop left an instruction running: %+v", rounds)
				}
			} else if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[1].StartedBy != wire.WorkerRoundStartedByInstruction {
				t.Errorf("refused update suppressed a later instruction: %+v", rounds)
			}
		})
	}
}

func TestWorkerDefaultsThroughAStagedUpdate(t *testing.T) {
	p := newProgramHost(t)
	const allow = "  - category: tool\n    pattern: task\n    effect: allow\n"
	for _, c := range []struct {
		name, value string
	}{
		{"change omitted bound", "3"},
		{"explicit null", "NULL"},
	} {
		t.Run(c.name, func(t *testing.T) {
			program := `sqlite3 "$db/records.db" "BEGIN; INSERT INTO workers(agent_type, brief, scope) VALUES ('path-explorer', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '{\"mode\":\"read\"}'); UPDATE workers SET results_ahead = ` + c.value + ` WHERE agent_type = 'path-explorer'; COMMIT"`
			s := p.startsWorkers(t, program, wire.CreateSessionRequest{}, allow)
			testutil.FailErr(t, "commit worker and its bound", s.prompt(t.Context()))
			names := s.startedWorkers(t)
			if c.value == "NULL" {
				if len(names) != 0 || !strings.Contains(s.toolText(t), policycode.ToolArgsInvalid.String()) {
					t.Errorf("explicit NULL started %v: %s", names, s.toolText(t))
				}
				return
			}
			bounds := s.column(t, `SELECT CAST(results_ahead AS TEXT) FROM workers WHERE session_id = ?`)
			if len(names) != 1 || names[0] == "" || !slices.Equal(bounds, []string{c.value}) {
				t.Errorf("worker names %v, bounds %v, want one worker with bound %s: %s", names, bounds, c.value, s.toolText(t))
			}
		})
	}
}

func TestWorkerInvalidWorkflowIDCannotStartAnUnplannedWorker(t *testing.T) {
	p := newProgramHost(t)
	const allow = "  - category: tool\n    pattern: task\n    effect: allow\n"
	program := `sqlite3 "$db/records.db" "INSERT INTO workers(agent_type, brief, scope, workflow_work_id) VALUES ('path-explorer', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '{\"mode\":\"read\"}', X'616263')"`
	s := p.startsWorkers(t, program, wire.CreateSessionRequest{}, allow)
	testutil.FailErr(t, "start worker", s.prompt(t.Context()))
	if names := s.startedWorkers(t); len(names) != 0 || !strings.Contains(s.toolText(t), policycode.ToolArgsInvalid.String()) {
		t.Fatalf("binary workflow identity started %v: %s", names, s.toolText(t))
	}
}

func TestWorkerInvalidFileListPrecedesApprovalPolicy(t *testing.T) {
	p := newProgramHost(t)
	const deny = "  - category: tool\n    pattern: task\n    effect: deny\n"
	program := `sqlite3 "$db/records.db" "INSERT INTO workers(agent_type, brief, scope, files) VALUES ('path-explorer', '{\"goal\":\"Read the notes\",\"done_when\":[\"The notes are read\"]}', '{\"mode\":\"read\"}', '[\"notes.txt\",42]')"`
	s := p.startsWorkers(t, program, wire.CreateSessionRequest{}, deny)
	testutil.FailErr(t, "submit invalid file list", s.prompt(t.Context()))
	if names := s.startedWorkers(t); len(names) != 0 || !strings.Contains(s.toolText(t), policycode.ToolArgsInvalid.String()) || s.toolApprovals(t) != 0 {
		t.Fatalf("invalid list reached approval or started %v: %s", names, s.toolText(t))
	}
}
