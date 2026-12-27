package workerplan_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func receipt(id, command string, verdict evidence.GateVerdict) workercompletion.WorkerInvocationReceipt {
	return workercompletion.WorkerInvocationReceipt{
		ID: id, CheckID: id, WorkerJobID: "job", Tool: "verify", Status: api.InvocationStatusCompleted,
		Command: command, Verdict: string(verdict), SourceRevision: "rev", SourceRootDigest: "root",
	}
}

// Each typed criterion passes on its own evidence and fails with a reason
// that names what is missing.
func TestEachCriterionIsDecidedByItsOwnEvidence(t *testing.T) {
	env := newPlanEnv(t)
	env.diff.uncommitted = map[string]bool{"pkg/uncommitted.go": true}
	env.diff.sinceBase = map[string]bool{"pkg/committed.go": true}
	env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{
		"child": {
			receipt("first", "go test ./flaky/...", evidence.GateVerdictFailed),
			receipt("second", "go test ./flaky/...", evidence.GateVerdictPassed),
			receipt("third", "go test ./broken/...", evidence.GateVerdictPassed),
			receipt("fourth", "go test ./broken/...", evidence.GateVerdictFailed),
		},
	}
	delivered := workerplan.DeliveryInput{
		Job:           &api.WorkerTask{ID: "job", ChildSessionID: "child"},
		ProjectDir:    "/repo",
		JobComplete:   true,
		Summary:       "Implemented package changes.",
		ModifiedPaths: []string{"pkg/diverged.go"},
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
	noWorkspace := delivered
	noWorkspace.ProjectDir = ""

	for _, tc := range []struct {
		criterion string
		in        workerplan.DeliveryInput
		detail    string
	}{
		{"job:complete", delivered, ""},
		{"job:complete", incomplete, "round_incomplete"},
		{"summary:present", delivered, ""},
		{"summary:present", incomplete, "summary_empty"},
		{"file:modified:pkg/diverged.go", delivered, ""},
		{"file:modified:pkg/reported.go", delivered, ""},
		{"file:modified:pkg/stat.go", delivered, ""},
		{"file:modified:pkg/uncommitted.go", delivered, ""},
		{"file:modified:pkg/committed.go", delivered, ""},
		{"file:modified:pkg/untouched.go", delivered, "file_unmodified"},
		{"file:modified:pkg/uncommitted.go", noWorkspace, "file_unmodified"},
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

func TestUnreadableEvidenceKeepsTestUnknownAndPreservesSurveyErrors(t *testing.T) {
	env := newPlanEnv(t)
	env.source.err = errors.New("evidence store offline")
	env.source.runs = map[string][]workercompletion.WorkerInvocationReceipt{"child": {receipt("first", "go test ./...", evidence.GateVerdictPassed)}}
	out, err := env.svc.EvaluateCriteria(t.Context(), workerplan.DeliveryInput{
		Worker:       workerrecords.Worker{Criteria: []string{"test:pass:go test ./..."}},
		Job:          &api.WorkerTask{ID: "job", ChildSessionID: "child"},
		ChangeReport: &api.WorkerChangeReport{SourceRevision: "rev", SourceRootDigest: "root", SettledCheckIds: []string{"first"}},
	})
	testutil.FailErr(t, "evaluate unavailable test", err)
	if len(out) != 1 || out[0].Passed || out[0].Detail != "run_missing" {
		t.Fatalf("unavailable check = %+v", out)
	}
	in := workerplan.DeliveryInput{
		Worker:        workerrecords.Worker{Criteria: []string{"file:modified:edited.go"}},
		SurveyError:   env.source.err,
		ModifiedPaths: []string{"edited.go"},
	}
	if outcomes, err := env.svc.EvaluateCriteria(t.Context(), in); !errors.Is(err, env.source.err) || len(outcomes) != 0 {
		t.Fatalf("partial survey produced outcomes %v, error %v", outcomes, err)
	}
	in.ChangeReport = &api.WorkerChangeReport{ChangedPaths: []string{"edited.go"}}
	outcomes, err := env.svc.EvaluateCriteria(t.Context(), in)
	testutil.FailErr(t, "evaluate reported edit", err)
	if len(outcomes) != 1 || !outcomes[0].Passed {
		t.Fatalf("reported edit = %v", outcomes)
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
		Tool: "verify", Status: api.InvocationStatusCompleted, Verdict: api.SourceVerdictPassed,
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

func TestRoundCriterionReadsTheSettledTranscriptWithoutSurveyingAgain(t *testing.T) {
	env := newPlanEnv(t)
	const command = "go test ./..."
	const criterion = "test:pass:" + command
	w := env.worker(t, workerrecords.WorkerSpec{Name: "impl", Criteria: []string{"summary:present", criterion}})
	env.startRound(t, w.ID, "checked")
	testdbseed.InsertChildSession(t, env.db, "child", env.coord.SessionID)
	repos := store.NewSQL(env.db)
	checks := verification.New(repos.Sessions, repos.Transcript, nil, transcript.New(repos.Sessions, repos.Transcript, nil, nil, nil))
	checks.SetDataDir(t.TempDir())
	checks.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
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
	record("settled")
	surveys := 0
	checks.SetRevisionSource(func(context.Context, string) (string, string) {
		surveys++
		return "rev", "root"
	})
	source, ids := checks.SettledWorkerChecks(t.Context(), task)
	report := &api.WorkerChangeReport{SourceRevision: source.Revision, SourceRootDigest: source.RootDigest, SettledCheckIds: ids}
	out, err := svc.EvaluateRoundDelivery(t.Context(), workerplan.DeliveryInput{
		Job: task, JobComplete: true, Summary: "Delivered", ChangeReport: report,
	})
	testutil.FailErr(t, "evaluate round", err)
	if len(out) != 2 || !out[0].Passed || !out[1].Passed {
		t.Fatalf("delivery outcomes = %+v", out)
	}
	env.recordOutcomes(t, env.settleRound(t, task.ID), out...)
	task.Result = &api.WorkerResult{ChangeReport: report}
	env.jobs[task.ID] = task
	if verdict := env.closeout(t); !verdict.OK {
		t.Fatalf("matching checks = %+v", verdict)
	}
	record("late")
	if verdict := env.closeout(t); verdict.OK || len(verdict.Unmet) != 1 || verdict.Unmet[0] != criterion {
		t.Fatalf("late check invalidated the wrong outcomes: %+v", verdict)
	}
	if surveys != 1 {
		t.Fatalf("settlement, delivery and closeout made %d surveys", surveys)
	}
}

func TestRoundCriteriaSelectEachCommandFromSettledChecks(t *testing.T) {
	env := newPlanEnv(t)
	project := receipt("project", "go test ./...", evidence.GateVerdictPassed)
	project.Cwd = "."
	target := receipt("target", "go test ./pkg", evidence.GateVerdictPassed)
	target.Cwd, target.Tool, target.IsCheck = ".", "command", true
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
