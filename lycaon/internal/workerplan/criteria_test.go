package workerplan_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func receipt(id, command string, verdict evidence.GateVerdict) workercompletion.WorkerInvocationReceipt {
	return workercompletion.WorkerInvocationReceipt{
		ID: id, CheckID: id, WorkerJobID: "job", Tool: "command", IsCheck: true, Cwd: ".", Status: api.InvocationStatusCompleted,
		Command: command, Verdict: string(verdict), SourceRevision: "rev", SourceRootDigest: "root",
	}
}

// Each typed criterion passes on its own evidence and fails with a reason
// that names what is missing.
func TestEachCriterionIsDecidedByItsOwnEvidence(t *testing.T) {
	env := newPlanEnv(t)
	env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{
		"child": {
			receipt("first", "go test ./flaky/...", evidence.GateVerdictFailed),
			receipt("second", "go test ./flaky/...", evidence.GateVerdictPassed),
			receipt("third", "go test ./broken/...", evidence.GateVerdictPassed),
			receipt("fourth", "go test ./broken/...", evidence.GateVerdictFailed),
		},
	}
	delivered := workerplan.DeliveryInput{
		Job:         &api.WorkerTask{ID: "job", ChildSessionID: "child"},
		JobComplete: true,
		Summary:     "Implemented package changes.",
		ChangeReport: &api.WorkerChangeReport{
			SourceRevision: "rev", SourceRootDigest: "root", SettledCheckIds: []string{"first", "second", "third", "fourth"},
			ChangedPaths: []string{"pkg/reported.go"},
			DiffStat:     []api.WorkerDiffStat{{Path: "pkg/stat.go"}},
		},
	}
	incomplete := delivered
	incomplete.JobComplete, incomplete.Summary = false, "   "
	noSession := delivered
	noSession.Job = &api.WorkerTask{ID: "job"}
	unread := delivered
	unread.ChangeReport = &api.WorkerChangeReport{WorkspaceDirty: true}

	for _, tc := range []struct {
		criterion string
		in        workerplan.DeliveryInput
		detail    string
	}{
		{"job:complete", delivered, ""},
		{"job:complete", incomplete, "round_incomplete"},
		{"summary:present", delivered, ""},
		{"summary:present", incomplete, "summary_empty"},
		{"file:modified:pkg/reported.go", delivered, ""},
		{"file:modified:pkg/stat.go", delivered, ""},
		{"file:modified:pkg/untouched.go", delivered, "file_unmodified"},
		{"file:modified:pkg/reported.go", unread, "file_unreadable"},
		{"file:modified:", delivered, "target_empty"},
		{"test:pass:go test ./flaky/...", delivered, ""},
		{"test:pass:go test ./broken/...", delivered, "run_failed"},
		{"test:pass:go test ./never/...", delivered, "run_missing"},
		{"test:pass:", delivered, "target_empty"},
		{"test:pass:go test ./flaky/...", noSession, "run_missing"},
		{"reviewed by a person", delivered, ""},
	} {
		tc.in.Worker = workerrecords.Worker{BaseSHA: "abc1234", Criteria: []string{tc.criterion}}
		outcomes, err := env.svc.EvaluateCriteria(t.Context(), tc.in)
		testutil.FailErr(t, tc.criterion, err)
		want := workerrecords.CriterionOutcome{Criterion: tc.criterion, Passed: tc.detail == "", Detail: tc.detail}
		if len(outcomes) != 1 || outcomes[0] != want {
			t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
		}
	}
}

func TestRoundDeliveryIsEvaluatedAgainstItsWorkersCriteria(t *testing.T) {
	env := newPlanEnv(t)
	w := env.worker(t, workerrecords.WorkerSpec{Name: "with-criteria", Criteria: []string{"job:complete", "summary:present"}})
	env.startRound(t, w.ID, "job-1")
	plain := env.worker(t, workerrecords.WorkerSpec{Name: "plain"})
	env.startRound(t, plain.ID, "job-2")

	outcomes, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
		Job: &api.WorkerTask{ID: "job-1", ParentSessionID: env.coord.SessionID}, JobComplete: true,
	})
	testutil.FailErr(t, "evaluate", err)
	want := []workerrecords.CriterionOutcome{
		{Criterion: "job:complete", Passed: true},
		{Criterion: "summary:present", Detail: "summary_empty"},
	}
	if len(outcomes) != 2 || outcomes[0] != want[0] || outcomes[1] != want[1] {
		t.Fatalf("outcomes = %+v, want %+v", outcomes, want)
	}

	for _, jobID := range []string{"job-2", "job-of-no-worker"} {
		outcomes, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
			Job: &api.WorkerTask{ID: jobID, ParentSessionID: env.coord.SessionID}, JobComplete: true,
		})
		testutil.FailErr(t, "evaluate "+jobID, err)
		if outcomes != nil {
			t.Fatalf("%s: outcomes = %+v, want none", jobID, outcomes)
		}
	}
}

// A survey starts where its round did, so what the worker changed before counts
// until it is dropped. Other workers' changes never do.
func TestFileCriterionCountsTheWorkersStandingChanges(t *testing.T) {
	env := newPlanEnv(t)
	w := env.worker(t, workerrecords.WorkerSpec{Name: "writer", Criteria: []string{"file:modified:first.go"}})
	other := env.worker(t, workerrecords.WorkerSpec{Name: "other"})
	deliver := func(worker workerrecords.Worker, job string, paths ...string) string {
		t.Helper()
		env.startRound(t, worker.ID, job)
		env.jobs[job] = &api.WorkerTask{
			ID: job, ParentSessionID: env.coord.SessionID, Status: api.WorkerStatusComplete,
			Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}},
		}
		return env.settleRound(t, job)
	}
	deliver(other, "others-round", "first.go")
	deliver(w, "round-0", "zero.go")
	if verdict := env.closeout(t); verdict.Gap != workerplan.GapCriteriaUnmet {
		t.Fatalf("another worker's change was credited: %+v", verdict)
	}
	first := deliver(w, "round-1", "first.go")
	deliver(w, "round-2", "second.go")
	if verdict := env.closeout(t); !verdict.OK {
		t.Fatalf("the worker's own earlier change was lost: %+v", verdict)
	}
	_, err := env.records.SetChange(t.Context(), env.coord, workerrecords.Op{ID: "reject"}, first, workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject the earlier change", err)
	if verdict := env.closeout(t); verdict.Gap != workerplan.GapCriteriaUnmet {
		t.Fatalf("a rejected change was credited: %+v", verdict)
	}
}

// A delivery may pass a criterion on an earlier round's change. Whatever drops
// that change afterwards also takes the pass away, recorded or not.
func TestARecordedFilePassEndsWithTheChangeBehindIt(t *testing.T) {
	const criterion = "file:modified:first.go"
	set := func(change workerrecords.Change) func(*testing.T, *planEnv, string) {
		return func(t *testing.T, env *planEnv, result string) {
			_, err := env.records.SetChange(t.Context(), env.coord, workerrecords.Op{ID: "drop"}, result, change)
			testutil.FailErr(t, "drop the change", err)
		}
	}
	for name, drop := range map[string]func(*testing.T, *planEnv, string){
		"rejected": set(workerrecords.Change{State: workerrecords.ChangeRejected}),
		"shelved":  set(workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "defer"}),
		"rewound":  rewindLanding,
	} {
		for _, recorded := range []bool{true, false} {
			for _, again := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/recorded=%v/changed again=%v", name, recorded, again), func(t *testing.T) {
					env := newPlanEnv(t)
					w := env.worker(t, workerrecords.WorkerSpec{Name: "writer", Criteria: []string{criterion}})
					var results []string
					rounds := [][]string{{"first.go"}, {"second.go"}}
					if again {
						rounds[1] = append(rounds[1], "first.go")
					}
					for i, paths := range rounds {
						job := &api.WorkerTask{
							ID: fmt.Sprintf("round-%d", i), ParentSessionID: env.coord.SessionID, Status: api.WorkerStatusComplete,
							Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: paths}},
						}
						env.startRound(t, w.ID, job.ID)
						env.jobs[job.ID] = job
						outcomes, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
							Job: job, JobComplete: true, ChangeReport: job.Result.ChangeReport,
						})
						testutil.FailErr(t, "evaluate delivery", err)
						results = append(results, env.settleRound(t, job.ID))
						if recorded {
							env.recordOutcomes(t, results[i], outcomes...)
						}
					}
					if verdict := env.closeout(t); !verdict.OK {
						t.Fatalf("the standing change was not credited: %+v", verdict)
					}
					drop(t, env, results[0])
					if verdict := env.closeout(t); verdict.OK != again || (!again && !slices.Equal(verdict.Unmet, []string{criterion})) {
						t.Fatalf("closeout after the first change was dropped = %+v", verdict)
					}
				})
			}
		}
	}
}

// rewindLanding lands result in a later turn of the chat and rewinds to before it.
func rewindLanding(t *testing.T, env *planEnv, result string) {
	t.Helper()
	ctx, session := t.Context(), env.coord.SessionID
	repos := store.NewSQL(env.db)
	testutil.FailErr(t, "open the landing turn", repos.Transcript.AppendMessages(ctx, session,
		api.Message{ID: "land-it", Role: api.MessageRoleUser, Content: "Land it."}))
	_, err := env.db.ExecContext(ctx, `
		INSERT INTO source_operations (id, project_id, origin, cause, session_id, job_id, turn, capture_quality, started_ts, committed_ts)
		SELECT 'landing', s.project_id, 'agent', ?, s.id, r.worker_job_id, t.turn, 'exact', r.created_at, r.created_at
		FROM sessions s JOIN session_source_turns t ON t.session_id = s.id AND t.opening_message_id = 'land-it', worker_results r
		WHERE s.id = ? AND r.id = ?`, sourceledger.CauseOverlayPromote, session, result)
	testutil.FailErr(t, "record the landing", err)
	_, err = env.db.ExecContext(ctx, `
		INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at)
		SELECT 'landed', worker_job_id, '/repo', created_at FROM worker_results WHERE id = ?`, result)
	testutil.FailErr(t, "store the landed change", err)
	_, err = env.records.SetChange(ctx, env.coord, workerrecords.Op{ID: "land"}, result, workerrecords.Change{
		State: workerrecords.ChangeLanded, LandedChangeID: "landed",
	})
	testutil.FailErr(t, "land the change", err)
	if verdict := env.closeout(t); !verdict.OK {
		t.Fatalf("the landed change was not credited: %+v", verdict)
	}
	testutil.FailErr(t, "prepare rewind", repos.Rewind.PrepareRewind(ctx, store.RewindOperation{
		ID: "rewind", SessionID: session, AnchorMessageID: "land-it", InputDigest: "digest",
	}))
	testutil.FailErr(t, "apply rewind files", repos.Rewind.SetRewindPhase(ctx, "rewind", store.RewindFilesApplied, ""))
	_, err = repos.Rewind.CommitRewind(ctx, "rewind", session, "land-it", api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
}

// Changes that could not be read are unknown, in every later answer too: after
// another round, and whether or not the delivery stored its outcome. Another
// readable change, or dropping the unread round, settles the question.
func TestUnreadChangesStayUnreadUntilCloseout(t *testing.T) {
	const criterion = "file:modified:first.go"
	unread := &api.WorkerChangeReport{WorkspaceDirty: true}
	paths := func(paths ...string) *api.WorkerChangeReport { return &api.WorkerChangeReport{ChangedPaths: paths} }
	partly := func(paths ...string) *api.WorkerChangeReport {
		return &api.WorkerChangeReport{WorkspaceDirty: true, ChangedPaths: paths}
	}
	for name, tc := range map[string]struct {
		rounds []*api.WorkerChangeReport
		reject bool
		detail string
	}{
		"only round":             {rounds: []*api.WorkerChangeReport{unread}, detail: "file_unreadable"},
		"before a readable one":  {rounds: []*api.WorkerChangeReport{unread, paths("second.go")}, detail: "file_unreadable"},
		"after a readable one":   {rounds: []*api.WorkerChangeReport{paths("second.go"), unread}, detail: "file_unreadable"},
		"rejected":               {rounds: []*api.WorkerChangeReport{unread, paths("second.go")}, reject: true, detail: "file_unmodified"},
		"changed in a later one": {rounds: []*api.WorkerChangeReport{unread, paths("first.go")}},
		"changed before":         {rounds: []*api.WorkerChangeReport{paths("first.go"), unread}},
		"partly read":            {rounds: []*api.WorkerChangeReport{partly("second.go")}, detail: "file_unreadable"},
		"partly read before":     {rounds: []*api.WorkerChangeReport{partly("second.go"), paths("third.go")}, detail: "file_unreadable"},
		"in the part read":       {rounds: []*api.WorkerChangeReport{partly("first.go")}},
	} {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/recorded=%v", name, recorded), func(t *testing.T) {
				env := newPlanEnv(t)
				w := env.worker(t, workerrecords.WorkerSpec{Name: "writer", Criteria: []string{criterion}})
				for i, report := range tc.rounds {
					job := &api.WorkerTask{
						ID: fmt.Sprintf("round-%d", i), ParentSessionID: env.coord.SessionID, Status: api.WorkerStatusComplete,
						Result: &api.WorkerResult{ChangeReport: report},
					}
					env.startRound(t, w.ID, job.ID)
					env.jobs[job.ID] = job
					outcomes, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{Job: job, JobComplete: true, ChangeReport: report})
					testutil.FailErr(t, "evaluate delivery", err)
					result := env.settleRound(t, job.ID)
					if recorded {
						env.recordOutcomes(t, result, outcomes...)
					}
					if tc.reject && i == 0 {
						_, err := env.records.SetChange(t.Context(), env.coord, workerrecords.Op{ID: "reject"}, result, workerrecords.Change{State: workerrecords.ChangeRejected})
						testutil.FailErr(t, "reject the unread round", err)
					}
				}
				verdict := env.closeout(t)
				if verdict.OK != (tc.detail == "") || len(verdict.Outcomes) != 1 && tc.detail != "" ||
					tc.detail != "" && verdict.Outcomes[0].Detail != tc.detail {
					t.Fatalf("closeout = %+v, want detail %q", verdict, tc.detail)
				}
			})
		}
	}
}

func TestUnreadableEvidenceKeepsTestUnknown(t *testing.T) {
	env := newPlanEnv(t)
	env.source.err = errors.New("evidence store offline")
	env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{"child": {receipt("first", "go test ./...", evidence.GateVerdictPassed)}}
	out, err := env.svc.EvaluateCriteria(t.Context(), workerplan.DeliveryInput{
		Worker:       workerrecords.Worker{Criteria: []string{"test:pass:go test ./..."}},
		Job:          &api.WorkerTask{ID: "job", ChildSessionID: "child"},
		ChangeReport: &api.WorkerChangeReport{SourceRevision: "rev", SourceRootDigest: "root", SettledCheckIds: []string{"first"}},
	})
	testutil.FailErr(t, "evaluate unavailable test", err)
	if len(out) != 1 || out[0].Passed || out[0].Detail != "run_unreadable" {
		t.Fatalf("unavailable check = %+v", out)
	}
}

func TestRoundTestPassRequiresSettledChecks(t *testing.T) {
	const criterion = "test:pass:go test ./pkg/..."
	env := newPlanEnv(t)
	w := env.worker(t, workerrecords.WorkerSpec{Name: "impl", Criteria: []string{criterion}})
	env.startRound(t, w.ID, "old")
	env.settleRound(t, "old")
	env.startRound(t, w.ID, "current")
	check := workercompletion.WorkerInvocationReceipt{
		ID: "pass", CheckID: "check", WorkerJobID: "current", Command: "go test ./pkg/...", Cwd: ".",
		Tool: "command", IsCheck: true, Status: api.InvocationStatusCompleted, Verdict: api.SourceVerdictPassed,
		SourceRevision: "revision", SourceRootDigest: "root",
	}
	prior, delayed := check, check
	prior.WorkerJobID = "old"
	delayed.ID, delayed.CheckID = "late", "later"
	report := api.WorkerChangeReport{
		ChangedPaths: []string{"pkg/a.go"}, Changed: &api.ChangedPathSummary{Files: 1},
		SourceRevision: "revision", SourceRootDigest: "root", SettledCheckIds: []string{"pass"},
	}
	assertDelivery := func(name string, delivered api.WorkerChangeReport, detail string, runs ...workercompletion.WorkerInvocationReceipt) {
		t.Helper()
		env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{"child": runs}
		out, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
			Job:         &api.WorkerTask{ID: "current", ParentSessionID: env.coord.SessionID, ChildSessionID: "child"},
			JobComplete: true, ChangeReport: &delivered,
		})
		testutil.FailErr(t, name, err)
		if len(out) != 1 || out[0].Detail != detail || out[0].Passed != (detail == "") {
			t.Errorf("%s: outcomes %+v, want detail %q", name, out, detail)
		}
	}
	assertDelivery("settled pass", report, "", check)
	stored := check
	stored.Tool = verification.ProducerVerify
	assertDelivery("pass stored by the retired tool", report, "", stored)
	assertDelivery("previous job on same child", report, "run_missing", prior)
	assertDelivery("absent revision", api.WorkerChangeReport{}, "run_missing", check)
	other := report
	other.SourceRootDigest = "other"
	assertDelivery("other root", other, "run_missing", check)
	other = report
	other.SourceRevision = "later"
	assertDelivery("different revision", other, "run_missing", check)
	assertDelivery("late matching pass", report, "run_missing", check, delayed)
	unknown := check
	unknown.Verdict = api.SourceVerdictUnverifiable
	assertDelivery("unverifiable", report, "run_missing", unknown)

	id := env.settleRound(t, "current")
	env.jobs["current"] = &api.WorkerTask{
		ID: "current", Status: api.WorkerStatusComplete, ChildSessionID: "child", Result: &api.WorkerResult{ChangeReport: &report},
	}
	env.source.runs["child"] = []workercompletion.WorkerInvocationReceipt{check}
	if verdict := env.closeout(t); !verdict.OK {
		t.Errorf("unrecorded matching result = %+v", verdict)
	}
	env.recordOutcomes(t, id, workerrecords.CriterionOutcome{Criterion: criterion, Passed: true})
	env.source.runs["child"] = append(env.source.runs["child"], delayed)
	if verdict := env.closeout(t); verdict.OK || len(verdict.Outcomes) != 1 || verdict.Outcomes[0].Detail != "run_missing" {
		t.Errorf("recorded pass after a late run = %+v", verdict)
	}
	env.source.runs["child"] = []workercompletion.WorkerInvocationReceipt{check}
	env.jobs["current"].Result.ChangeReport = nil
	if verdict := env.closeout(t); verdict.OK || verdict.Gap != workerplan.GapCriteriaUnmet {
		t.Errorf("unbound legacy pass = %+v", verdict)
	}
}

type checkHistory struct {
	transcript.Transcript
	inspector.EvidenceStore
	fail string
}

func (h *checkHistory) GetWorkerJobMessages(ctx context.Context, id, job string) ([]api.Message, error) {
	if h.fail == "transcript" {
		h.fail = ""
		return nil, errors.New("transcript unavailable")
	}
	return h.Transcript.GetWorkerJobMessages(ctx, id, job)
}

func (h *checkHistory) ReadAll(ctx context.Context, dir, run, slot string, gate evidence.GateType) ([]evidence.Record, error) {
	if h.fail == "evidence" {
		h.fail = ""
		return nil, errors.New("evidence unavailable")
	}
	return h.EvidenceStore.ReadAll(ctx, dir, run, slot, gate)
}

func TestRoundCriterionReadsTheSettledTranscriptWithoutSurveyingAgain(t *testing.T) {
	for _, step := range []string{"settlement", "delivery", "closeout"} {
		for _, source := range []string{"transcript", "evidence"} {
			t.Run(step+"/"+source, func(t *testing.T) { exerciseRoundCheck(t, step, source) })
		}
	}
	t.Run("missing", func(t *testing.T) { exerciseRoundCheck(t, "missing", "") })
	t.Run("readable", func(t *testing.T) { exerciseRoundCheck(t, "readable", "") })
}

func exerciseRoundCheck(t *testing.T, step, source string) {
	t.Helper()
	env := newPlanEnv(t)
	const command = "go test ./..."
	const criterion = "test:pass:" + command
	w := env.worker(t, workerrecords.WorkerSpec{Name: "impl", Criteria: []string{"summary:present", criterion}})
	env.startRound(t, w.ID, "checked")
	testdbseed.InsertChildSession(t, env.db, "child", env.coord.SessionID)
	repos := store.NewSQL(env.db)
	history := &checkHistory{Transcript: repos.Transcript, EvidenceStore: inspector.NewJSONLStore(inspector.DefaultEvidenceDir)}
	checks := verification.New(repos.Sessions, history, nil, transcript.New(repos.Sessions, history, nil, nil, nil))
	checks.SetDeliveries(repos.Deliveries)
	checks.SetDataDir(t.TempDir())
	checks.SetEvidenceStore(history)
	deps := env.deps()
	deps.Checks = checks
	svc, err := workerplan.New(deps)
	testutil.FailErr(t, "build plan", err)
	env.svc = svc
	task := &api.WorkerTask{ID: "checked", ParentSessionID: env.coord.SessionID, ChildSessionID: "child", Status: api.WorkerStatusComplete}
	record := func(id string) {
		t.Helper()
		testutil.FailErr(t, "append worker check", repos.Transcript.AppendMessages(t.Context(), task.ChildSessionID, api.Message{
			ID: id, WorkerID: task.ID, Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: id, ToolArgs: map[string]any{"command": command},
				Invocation: &api.InvocationReceipt{ID: id, ToolCallID: id, Tool: "verify", Status: api.InvocationStatusCompleted,
					SourceRevision: "rev", SourceRootDigest: "root", SourceVerdict: api.SourceVerdictPassed},
			},
		}))
	}
	if step != "missing" {
		record("settled")
	}
	surveys := 0
	checks.SetRevisionSource(func(context.Context, string) (string, string) {
		surveys++
		return "rev", "root"
	})
	wantSurveys := 1
	var detail string
	switch step {
	case "settlement":
		history.fail, detail, wantSurveys = source, "run_unreadable", 0
	case "delivery":
		detail = "run_unreadable"
	case "missing":
		detail, wantSurveys = "run_missing", 0
	}
	revision, ids, checkErr := checks.SettledWorkerChecks(t.Context(), task)
	if (checkErr != nil) != (step == "settlement") || len(ids) != wantSurveys {
		t.Fatalf("settled checks = %v, error = %v", ids, checkErr)
	}
	report := &api.WorkerChangeReport{SourceRevision: revision.Revision, SourceRootDigest: revision.RootDigest, SettledCheckIds: ids}
	if step == "delivery" {
		history.fail = source
	}
	out, err := svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
		Job: task, JobComplete: true, Summary: "Delivered", ChangeReport: report, CheckError: checkErr,
	})
	testutil.FailErr(t, "evaluate round", err)
	if len(out) != 2 || !out[0].Passed || out[1].Passed != (detail == "") || out[1].Detail != detail {
		t.Fatalf("delivery outcomes = %+v, want check detail %q", out, detail)
	}
	env.recordOutcomes(t, env.settleRound(t, task.ID), out...)
	task.Result = &api.WorkerResult{ChangeReport: report}
	env.jobs[task.ID] = task
	assertUnmet := func(v workerplan.CloseoutVerdict, want string) {
		t.Helper()
		if v.OK || len(v.Unmet) != 1 || v.Unmet[0] != criterion || len(v.Outcomes) != 2 ||
			!v.Outcomes[0].Passed || v.Outcomes[1].Passed || v.Outcomes[1].Detail != want {
			t.Fatalf("closeout = %+v, want only the check unmet with %q", v, want)
		}
	}
	if step == "closeout" {
		history.fail = source
		verdict, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID)
		testutil.FailErr(t, "close out during outage", err)
		assertUnmet(verdict, "run_unreadable")
	}
	if history.fail != "" {
		t.Fatalf("did not read %s during %s", history.fail, step)
	}
	if detail != "" {
		assertUnmet(env.closeout(t), detail)
	} else if verdict := env.closeout(t); !verdict.OK {
		t.Fatalf("matching checks = %+v", verdict)
	}
	record("late")
	if detail == "" {
		detail = "run_missing"
	}
	assertUnmet(env.closeout(t), detail)
	if surveys != wantSurveys {
		t.Fatalf("settlement, delivery and closeout made %d surveys, want %d", surveys, wantSurveys)
	}
}

func TestRoundCriteriaSelectEachCommandFromSettledChecks(t *testing.T) {
	env := newPlanEnv(t)
	project := receipt("project", "go test ./...", evidence.GateVerdictPassed)
	target := receipt("target", "go test ./pkg", evidence.GateVerdictPassed)
	env.source.declared = project.Command
	env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{"child": {project, target}}
	in := workerplan.DeliveryInput{
		Job:    &api.WorkerTask{ID: "job", ChildSessionID: "child"},
		Worker: workerrecords.Worker{Criteria: []string{"test:pass:" + project.Command, "test:pass:" + target.Command}},
	}
	evaluate := func(wantTarget bool) {
		t.Helper()
		proof, err := env.source.WorkerJobChecks(t.Context(), in.Job)
		testutil.FailErr(t, "load job checks", err)
		ids, comparable := proof.CheckIDs()
		if !comparable || len(ids) != len(env.source.runs["child"]) {
			t.Errorf("settled checks = %v, comparable = %v", ids, comparable)
		}
		in.ChangeReport = &api.WorkerChangeReport{SourceRevision: "rev", SourceRootDigest: "root", SettledCheckIds: ids}
		proof = proof.WithSettledChecks(in.ChangeReport)
		proof.Changed = &api.ChangedPathSummary{Files: 1}
		status, _, refs := workercompletion.SourceEvidenceView(proof)
		if status != workercompletion.EvidenceStatusSatisfied || len(refs) != 1 || refs[0] != project.ID {
			t.Errorf("project validation = %v, refs = %v", status, refs)
		}
		out, err := env.svc.EvaluateCriteria(t.Context(), in)
		testutil.FailErr(t, "evaluate both checks", err)
		if len(out) != 2 || !out[0].Passed || out[1].Passed != wantTarget || (!wantTarget && out[1].Detail != "run_missing") {
			t.Errorf("criteria = %+v", out)
		}
	}
	evaluate(true)
	retry := target
	retry.ID, retry.CheckID = "retry", "retry"
	retry.SourceRevision, retry.SourceRootDigest, retry.Verdict = "", "", api.SourceVerdictUnverifiable
	env.source.runs["child"] = append(env.source.runs["child"], retry)
	evaluate(false)
}

type damagedPlanJobs struct {
	jobs    fakeJobs
	damaged map[string]bool
}

func (j damagedPlanJobs) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if j.damaged[id] {
		return nil, false, fmt.Errorf("job %s: %w", id, db.ErrDamaged)
	}
	return j.jobs.ReadTask(ctx, id)
}

// A stored result can become unreadable after its round was judged. Whichever round
// it was, what it changed is then unknown and never "nothing": a pass stays while
// the change may stand, and ends once a change that may have carried it is dropped.
func TestALostResultIsNeverTakenForNoChange(t *testing.T) {
	const criterion = "file:modified:first.go"
	lose := map[string]func(env *planEnv, damaged map[string]bool, id string){
		"result": func(env *planEnv, _ map[string]bool, id string) { env.jobs[id].Result = nil },
		"job":    func(env *planEnv, _ map[string]bool, id string) { delete(env.jobs, id) },
		"damage": func(_ *planEnv, damaged map[string]bool, id string) { damaged[id] = true },
	}
	for _, tc := range []struct {
		lost, kind        string
		dropped, recorded bool
		detail            string
	}{
		{lost: "round-0", dropped: false, recorded: true},
		{lost: "round-0", dropped: false, recorded: false, detail: "file_unreadable"},
		{lost: "round-0", dropped: true, recorded: true, detail: "file_unmodified"},
		{lost: "round-0", dropped: true, recorded: false, detail: "file_unmodified"},
		{lost: "round-1", kind: "result", dropped: false, recorded: true},
		{lost: "round-1", kind: "result", dropped: false, recorded: false},
		{lost: "round-1", kind: "result", dropped: true, recorded: true, detail: "file_unreadable"},
		{lost: "round-1", kind: "result", dropped: true, recorded: false, detail: "file_unreadable"},
	} {
		for kind, lose := range lose {
			if tc.kind != "" && tc.kind != kind {
				continue
			}
			t.Run(fmt.Sprintf("%s of %s/dropped=%v/recorded=%v", kind, tc.lost, tc.dropped, tc.recorded), func(t *testing.T) {
				env := newPlanEnv(t)
				w := env.worker(t, workerrecords.WorkerSpec{Name: "writer", Criteria: []string{criterion}})
				var results []string
				for i, path := range []string{"first.go", "second.go"} {
					job := &api.WorkerTask{
						ID: fmt.Sprintf("round-%d", i), ParentSessionID: env.coord.SessionID, Status: api.WorkerStatusComplete,
						Result: &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{path}}},
					}
					env.startRound(t, w.ID, job.ID)
					env.jobs[job.ID] = job
					outcomes, err := env.svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{Job: job, JobComplete: true, ChangeReport: job.Result.ChangeReport})
					testutil.FailErr(t, "evaluate delivery", err)
					results = append(results, env.settleRound(t, job.ID))
					if tc.recorded {
						env.recordOutcomes(t, results[i], outcomes...)
					}
				}
				damaged := map[string]bool{}
				deps := env.deps()
				deps.Jobs = damagedPlanJobs{env.jobs, damaged}
				svc, err := workerplan.New(deps)
				testutil.FailErr(t, "build plan", err)
				lose(env, damaged, tc.lost)
				if tc.dropped {
					_, err := env.records.SetChange(t.Context(), env.coord, workerrecords.Op{ID: "reject"}, results[0], workerrecords.Change{State: workerrecords.ChangeRejected})
					testutil.FailErr(t, "reject the first change", err)
				}
				verdict, err := svc.CheckSessionCloseout(t.Context(), env.coord.SessionID)
				testutil.FailErr(t, "check closeout", err)
				if verdict.OK != (tc.detail == "") || tc.detail != "" && (len(verdict.Outcomes) != 1 || verdict.Outcomes[0].Detail != tc.detail) {
					t.Fatalf("closeout = %+v, want detail %q", verdict, tc.detail)
				}
			})
		}
	}
}
