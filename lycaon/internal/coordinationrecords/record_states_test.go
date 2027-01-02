package coordinationrecords_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerRoster struct {
	coordinationrecords.WorkerRosterSource
	tasks        []api.WorkerTask
	reservations []api.BoardReservationEntry
}

func (r workerRoster) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return r.tasks, nil
}

func (r workerRoster) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return nil, nil
}

func (r workerRoster) JobStop(ctx context.Context, jobID string) (*workerrecords.JobStop, error) {
	return nil, nil
}

func (r workerRoster) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	return nil, nil
}

func (r workerRoster) WorkerTouchedPaths(context.Context, string) ([]layeredfs.QualifiedPath, bool, error) {
	return nil, true, nil
}

func (r workerRoster) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return r.reservations, nil
}

type overlayPaths []coordinationrecords.OverlayPathEntry

func (o overlayPaths) OverlayPaths(context.Context, string, string, string) ([]coordinationrecords.OverlayPathEntry, []recordrelations.Incomplete, error) {
	return o, nil, nil
}

type reviewSubjects struct {
	coordinationrecords.ReviewSource
	subjects []coordinationrecords.ReviewSubjectRecord
}

func (r reviewSubjects) Subjects(context.Context, string) ([]coordinationrecords.ReviewSubjectRecord, error) {
	return r.subjects, nil
}

type sessionDrafts struct {
	workflowdrafts.Store
	records []workflowdrafts.Record
}

func (d sessionDrafts) ListBySession(context.Context, string) ([]workflowdrafts.Record, error) {
	return d.records, nil
}

// Coordination records of a folder the reader cannot see, and drafts that
// cannot be read, are reported and not merely left out.
func TestCoordinationRecordsSayWhatTheyLack(t *testing.T) {
	visible := projectroot.RootRef{ID: "r1", Label: "app", Path: t.TempDir(), IsPrimary: true}
	hidden := projectroot.RootRef{ID: "r2", Label: "secret", Path: t.TempDir()}
	bind := func(rootID string, drafts ...workflowdrafts.Record) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, coordinationrecords.Deps{
			SessionID: "s1", Roots: []projectroot.RootRef{visible, hidden}, VisibleRoots: map[string]bool{"r1": true},
			Workers: workerRoster{
				tasks:        []api.WorkerTask{{ID: "job-1", WorkspaceRootID: rootID, Files: []string{"a.go"}}},
				reservations: []api.BoardReservationEntry{{RootID: rootID, Path: "a.go", JobID: "job-1"}, {RootID: "r1", Path: "b.go", JobID: "gone"}},
			},
			Overlays: overlayPaths{{OverlayID: "o1", WorkerID: "w1", RootID: rootID, Path: "a.go"}},
			Reviews: reviewSubjects{subjects: []coordinationrecords.ReviewSubjectRecord{{
				AssignmentID: "as-1", RunID: "run-1", Facts: []coordinationrecords.ReviewSubjectFact{{ID: "f1", Kind: "file", ReviewPath: coordinationrecords.ReviewPath{RootID: rootID, Path: "a.go"}}},
			}}},
			WorkflowResolver: &workflowcatalog.Resolver{
				SessionStore: sessionDrafts{records: drafts},
				CatalogFor:   func(context.Context, string, string) *extpacks.EffectiveCatalog { return &extpacks.EffectiveCatalog{} },
			},
		})
		return readers
	}
	paths := []string{"SELECT path FROM worker_paths", "SELECT path FROM path_reservations WHERE task_id = 'job-1'", "SELECT path FROM overlay_paths"}
	var seen, unseen []recordtest.Answer
	for _, sql := range paths {
		seen = append(seen, recordtest.Answer{State: "visible", SQL: sql, Rows: 1, First: "a.go"})
		unseen = append(unseen, recordtest.Answer{State: "hidden", SQL: sql, Lacks: recordrelations.ReasonWithheld})
	}
	facts := "SELECT json_array_length(facts) FROM review_subjects"
	seen = append(seen, recordtest.Answer{State: "visible", SQL: facts, Rows: 1, First: "1"}, recordtest.Answer{State: "no drafts", SQL: "SELECT id FROM workflows"})
	unseen = append(unseen, recordtest.Answer{State: "hidden", SQL: facts, Rows: 1, First: "0", Lacks: recordrelations.ReasonWithheld},
		recordtest.Answer{State: "unreadable draft", SQL: "SELECT id FROM workflows", Lacks: recordrelations.ReasonUnreadable})
	seen = append(seen,
		recordtest.Answer{State: "visible", SQL: "SELECT root_id FROM path_reservations WHERE task_id = 'job-1'", Rows: 1, First: "r1"},
		recordtest.Answer{State: "task not recorded", SQL: "SELECT path || '|' || root_id FROM path_reservations WHERE task_id = 'gone'", Rows: 1, First: "b.go|r1"})
	recordtest.CheckAnswers(t, bind("r1"), true, seen)
	rootless := []recordtest.Answer{{State: "folder not recorded", Rows: 1, First: "a.go|folder unknown",
		SQL: "SELECT path || '|' || coalesce(root_id, 'folder unknown') FROM worker_paths WHERE task_id = 'job-1'"}}
	recordtest.CheckAnswers(t, bind(""), true, rootless)
	recordtest.CheckAnswers(t, bind("r2", workflowdrafts.Record{WorkflowID: "w", ManifestYAML: "id: ["}), true, unseen)
}

type sessionCosts struct {
	coordinationrecords.CostSource
	summary api.CostSummary
}

func (c sessionCosts) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return c.summary, nil
}

type sessionRuns struct {
	coordinationrecords.WorkflowRunSource
	runs []api.WorkflowRun
}

func (r sessionRuns) Runs(context.Context, string) ([]api.WorkflowRun, error) { return r.runs, nil }

func (r sessionRuns) Phases(_ context.Context, run string) ([]coordinationrecords.WorkflowPhaseRecord, error) {
	return []coordinationrecords.WorkflowPhaseRecord{
		{RunID: run, PhaseID: "review", Ordinal: 1, Terminal: true},
		{RunID: run, PhaseID: "plan", IsCurrent: true, NextPhase: "review"},
	}, nil
}

type sessionReviews struct {
	coordinationrecords.ReviewSource
}

func (sessionReviews) Runs(context.Context, string) ([]coordinationrecords.ReviewRunRecord, error) {
	return []coordinationrecords.ReviewRunRecord{{RunID: "run-1", Phase: "review"}, {RunID: "run-2", Phase: "plan"}}, nil
}

func (sessionReviews) Assignments(context.Context, string) ([]coordinationrecords.ReviewAssignmentRecord, error) {
	return []coordinationrecords.ReviewAssignmentRecord{{AssignmentID: "as-1", RunID: "run-1"}, {AssignmentID: "as-2", RunID: "run-2"}}, nil
}

// A figure that was not measured is NULL and never zero; a filter chooses rows
// without changing them; a worker reads its own report and no other.
func TestCoordinationRecordsKeepTheirOwnersFacts(t *testing.T) {
	reported := func(id, worker, brief string) api.WorkerTask {
		return api.WorkerTask{ID: id, WorkerRecordID: worker, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{Brief: brief}}}
	}
	deps := coordinationrecords.Deps{
		SessionID: "s1",
		Workers: workerRoster{tasks: []api.WorkerTask{
			reported("job-1", "w1", "done"), reported("job-2", "w2", "also done"), {ID: "job-3", WorkerRecordID: "w1"},
		}},
		Costs: sessionCosts{summary: api.CostSummary{
			EstimatedNanoUsd: 30, UnpricedTokens: 4, Coordinator: api.CostBreakdown{EstimatedNanoUsd: 10},
			Workers:           api.CostBreakdown{EstimatedNanoUsd: 20, TaskCount: 2},
			PricingProvenance: []api.CostPricingProvenance{{Source: "listed"}, {Source: "catalog"}},
		}},
		WorkflowRuns: sessionRuns{runs: []api.WorkflowRun{
			{ID: "run-1", WorkflowID: "review"}, {ID: "run-2", WorkflowID: "review", Failure: &api.WorkflowFailure{Code: "stopped", Phase: "plan"}},
		}},
		Reviews: sessionReviews{},
		GitWorktree: func(context.Context) (*api.BoardGitWorktree, error) {
			return &api.BoardGitWorktree{Branch: "work", BaseBranch: "main", AheadOfBase: 2}, nil
		},
	}
	bind := func(d coordinationrecords.Deps) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, d)
		return readers
	}
	recordtest.CheckAnswers(t, bind(deps), true, []recordtest.Answer{
		{State: "coordinator", SQL: "SELECT part, estimated_nano_usd, unpriced_tokens, task_count FROM costs", Rows: 4, First: "total|30|4|"},
		{State: "coordinator", SQL: "SELECT estimated_nano_usd, unpriced_tokens IS NULL, task_count FROM costs WHERE part = 'workers'", Rows: 1, First: "20|1|2"},
		{State: "coordinator", SQL: "SELECT source, priced_at IS NULL FROM cost_pricing", Rows: 2, First: "catalog|1"},
		{State: "coordinator", SQL: "SELECT source FROM cost_pricing WHERE source = 'listed'", Rows: 1, First: "listed"},
		{State: "coordinator", SQL: "SELECT id, failure_code IS NULL FROM workflow_run_details", Rows: 2, First: "run-1|1"},
		{State: "coordinator", SQL: "SELECT failure_code, failure_phase FROM workflow_run_details WHERE id = 'run-2'", Rows: 1, First: "stopped|plan"},
		{State: "coordinator", SQL: "SELECT phase_id, is_current, next_phase FROM workflow_phases WHERE run_id = 'run-1'", Rows: 2, First: "plan|1|review"},
		{State: "coordinator", SQL: "SELECT run_id FROM review_runs", Rows: 2, First: "run-1"},
		{State: "coordinator", SQL: "SELECT assignment_id FROM review_assignments WHERE run_id = 'run-2'", Rows: 1, First: "as-2"},
		{State: "coordinator", SQL: "SELECT task_id, brief FROM worker_reports", Rows: 2, First: "job-1|done"},
	})
	recordtest.CheckAnswers(t, bind(deps), false, []recordtest.Answer{
		{State: "linked worktree", SQL: "SELECT branch, base_branch, ahead_of_base FROM git_worktree", Rows: 1, First: "work|main|2"},
	})
	deps.IsWorker, deps.WorkerID = true, "w2"
	deps.GitWorktree = func(context.Context) (*api.BoardGitWorktree, error) { return nil, nil }
	recordtest.CheckAnswers(t, bind(deps), true, []recordtest.Answer{
		{State: "worker", SQL: "SELECT task_id, brief FROM worker_reports", Rows: 1, First: "job-2|also done"},
		{State: "worker", SQL: "SELECT assignment_id FROM review_assignments"},
	})
	recordtest.CheckAnswers(t, bind(deps), false, []recordtest.Answer{
		{State: "main checkout", SQL: "SELECT branch FROM git_worktree"},
	})
}

// emptySources hold nothing, or cannot be read when err is set.
type emptySources struct {
	findings.Store
	err error
}

func (e emptySources) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return nil, e.err
}

func (e emptySources) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return nil, e.err
}

func (e emptySources) JobStop(ctx context.Context, jobID string) (*workerrecords.JobStop, error) {
	return nil, nil
}

func (e emptySources) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	return nil, e.err
}

func (e emptySources) WorkerRounds(context.Context, string) ([]workerrecords.Round, []workerrecords.Message, error) {
	return nil, nil, e.err
}

func (e emptySources) MessageStates(context.Context, string) (map[int64]workerrecords.MessageState, error) {
	return nil, e.err
}

func (e emptySources) WorkerTouchedPaths(context.Context, string) ([]layeredfs.QualifiedPath, bool, error) {
	return nil, true, e.err
}

func (e emptySources) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return nil, e.err
}

func (e emptySources) OverlayPaths(context.Context, string, string, string) ([]coordinationrecords.OverlayPathEntry, []recordrelations.Incomplete, error) {
	return nil, nil, e.err
}

func (e emptySources) List(context.Context, string, int) ([]findings.Finding, error) {
	return nil, e.err
}

func (e emptySources) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return api.CostSummary{}, e.err
}

func (e emptySources) OfSession(context.Context, string) ([]workerdeliveries.Delivery, error) {
	return nil, e.err
}

func (e emptySources) Changes(context.Context, string, string) (api.WorkerMergeResult, error) {
	return api.WorkerMergeResult{}, e.err
}

func (e emptySources) DecideWith(context.Context, string, workerrecords.Worker, []workerrecords.Round) (map[string][]recordrelations.Name, error) {
	return nil, e.err
}

func (e emptySources) Decisions(context.Context, string, recordrelations.Name) ([]resultdecisions.Decision, error) {
	return nil, e.err
}

type emptyReviews struct{ err error }

func (e emptyReviews) Runs(context.Context, string) ([]coordinationrecords.ReviewRunRecord, error) {
	return nil, e.err
}

func (e emptyReviews) Assignments(context.Context, string) ([]coordinationrecords.ReviewAssignmentRecord, error) {
	return nil, e.err
}

func (e emptyReviews) Subjects(context.Context, string) ([]coordinationrecords.ReviewSubjectRecord, error) {
	return nil, e.err
}

type emptyRuns struct {
	coordinationrecords.WorkflowRunSource
	err error
}

func (e emptyRuns) Latest(context.Context, string) (*api.WorkflowRun, error) { return nil, e.err }

func (e emptyRuns) Runs(context.Context, string) ([]api.WorkflowRun, error) { return nil, e.err }

func (e emptyRuns) Phases(context.Context, string) ([]coordinationrecords.WorkflowPhaseRecord, error) {
	return nil, e.err
}

type emptyDrafts struct {
	workflowdrafts.Store
	err error
}

func (e emptyDrafts) ListBySession(context.Context, string) ([]workflowdrafts.Record, error) {
	return nil, e.err
}

type emptySecrets struct{ err error }

func (e emptySecrets) List(context.Context, string, string) ([]secretcap.Metadata, error) {
	return nil, e.err
}

// Every coordination relation tells a source without records from one that
// cannot be read: the first is an empty answer, the second fails.
func TestEveryCoordinationRelationTellsUnreadFromEmpty(t *testing.T) {
	const nothing, unread = "nothing recorded", "source unreadable"
	owners := []string{"workers", "worker_merge", "findings", "board", "workflows", "secrets"}
	table := map[recordrelations.Name]map[string]recordtest.Answer{}
	for _, rel := range recordrelations.All() {
		sql := "SELECT * FROM " + string(rel.Name)
		table[rel.Name] = map[string]recordtest.Answer{nothing: {SQL: sql}, unread: {SQL: sql, Fails: true}}
	}
	// A chat without cost has its parts, each with zero.
	table[recordrelations.Costs][nothing] = recordtest.Answer{SQL: "SELECT part, estimated_nano_usd FROM costs", Rows: 4, First: "total|0"}
	// result_changes requires an overlay_id filter.
	table[recordrelations.ResultChanges] = map[string]recordtest.Answer{
		nothing: {SQL: "SELECT * FROM result_changes WHERE overlay_id = 'ov-1'"},
		unread:  {SQL: "SELECT * FROM result_changes WHERE overlay_id = 'ov-1'", Fails: true},
	}
	// phase_exits is a staged-only write relation; committed exits are read from workflow_phases.
	table[recordrelations.PhaseExits][unread] = recordtest.Answer{Never: "staged-only write relation; exits are read from workflow_phases"}
	for _, rel := range []recordrelations.Name{recordrelations.WorkflowCompositions, recordrelations.WorkflowProposals, recordrelations.WorkflowSaves} {
		table[rel] = map[string]recordtest.Answer{
			nothing: {Never: "write-only relation with no reader bound"},
			unread:  {Never: "write-only relation with no reader bound"},
		}
	}
	for _, rel := range []recordrelations.Name{recordrelations.DecisionRequests, recordrelations.DecisionAnswers, recordrelations.UserQuestions, recordrelations.WorkerDetails} {
		table[rel] = map[string]recordtest.Answer{
			nothing: {Never: "bound by questionrelations"},
			unread:  {Never: "bound by questionrelations"},
		}
	}
	recordtest.CheckEveryState(t, owners, []string{nothing, unread}, table, func(_ recordrelations.Name, state string) *recordrelations.Readers {
		var err error
		if state == unread {
			err = errors.New("store unread")
		}
		sources, readers := emptySources{err: err}, &recordrelations.Readers{}
		coordinationrecords.Bind(readers, coordinationrecords.Deps{
			SessionID: "s1", Workers: sources, Deliveries: sources, Results: sources, Overlays: sources, Findings: sources, Costs: sources, Reviews: emptyReviews{err},
			WorkflowRuns: emptyRuns{err: err},
			WorkflowResolver: &workflowcatalog.Resolver{
				SessionStore: emptyDrafts{err: err},
				CatalogFor:   func(context.Context, string, string) *extpacks.EffectiveCatalog { return &extpacks.EffectiveCatalog{} },
			},
			Secrets: emptySecrets{err},
		})
		return readers
	})

	// git_worktree is owned by filesystem (outside the coordination owners list)
	// and must also distinguish an empty main checkout from a failed read.
	for _, tc := range []struct {
		state string
		err   error
		fails bool
	}{
		{state: nothing, err: nil, fails: false},
		{state: unread, err: errors.New("worktree unread"), fails: true},
	} {
		readers := &recordrelations.Readers{}
		err := tc.err
		coordinationrecords.Bind(readers, coordinationrecords.Deps{
			SessionID: "s1",
			GitWorktree: func(context.Context) (*api.BoardGitWorktree, error) {
				return nil, err
			},
		})
		recordtest.CheckAnswers(t, readers, false, []recordtest.Answer{
			{State: tc.state, SQL: "SELECT * FROM git_worktree", Fails: tc.fails},
		})
	}

	// Second-read failures: when the first read returns records and only the
	// follow-up read fails, each relation must return an error, never empty.
	secondErr := errors.New("second read failed")
	for _, tc := range []struct {
		name string
		sql  string
		deps coordinationrecords.Deps
	}{
		{
			name: "workflow_phases second read",
			sql:  "SELECT * FROM workflow_phases",
			deps: coordinationrecords.Deps{
				SessionID: "s1",
				WorkflowRuns: secondReadFailingRuns{
					runs: []api.WorkflowRun{{ID: "run-1", WorkflowID: "review"}},
					err:  secondErr,
				},
			},
		},
		{
			name: "worker_rounds second read",
			sql:  "SELECT * FROM worker_rounds",
			deps: coordinationrecords.Deps{
				SessionID: "s1",
				Workers: secondReadFailingWorkers{
					records:   []workerrecords.Worker{{ID: "w-1", AgentType: "implementer"}},
					roundsErr: secondErr,
				},
			},
		},
		{
			name: "worker_paths second read",
			sql:  "SELECT * FROM worker_paths",
			deps: coordinationrecords.Deps{
				SessionID: "s1",
				Workers: secondReadFailingWorkers{
					tasks:      []api.WorkerTask{{ID: "job-1", WorkerRecordID: "w-1"}},
					touchedErr: secondErr,
				},
			},
		},
		{
			name: "workers second read",
			sql:  "SELECT * FROM workers",
			deps: coordinationrecords.Deps{
				SessionID: "s1",
				Workers: secondReadFailingWorkers{
					board:      []api.BoardWorker{{WorkerID: "w-1", Name: "alpha", State: api.WorkerStateWorking}},
					recordsErr: secondErr,
				},
			},
		},
	} {
		readers := &recordrelations.Readers{}
		coordinationrecords.Bind(readers, tc.deps)
		recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
			{State: tc.name, SQL: tc.sql, Fails: true},
		})
	}
}

type secondReadFailingRuns struct {
	coordinationrecords.WorkflowRunSource
	runs []api.WorkflowRun
	err  error
}

func (s secondReadFailingRuns) Runs(context.Context, string) ([]api.WorkflowRun, error) {
	return s.runs, nil
}

func (s secondReadFailingRuns) Phases(context.Context, string) ([]coordinationrecords.WorkflowPhaseRecord, error) {
	return nil, s.err
}

type secondReadFailingWorkers struct {
	board      []api.BoardWorker
	tasks      []api.WorkerTask
	records    []workerrecords.Worker
	recordsErr error
	roundsErr  error
	touchedErr error
}

func (s secondReadFailingWorkers) BoardWorkers(context.Context, string) ([]api.BoardWorker, error) {
	return s.board, nil
}

func (s secondReadFailingWorkers) WorkerTasks(context.Context, string) ([]api.WorkerTask, error) {
	return s.tasks, nil
}

func (s secondReadFailingWorkers) WorkerRecords(context.Context, string) ([]workerrecords.Worker, error) {
	if s.recordsErr != nil {
		return nil, s.recordsErr
	}
	return s.records, nil
}

func (s secondReadFailingWorkers) JobStop(context.Context, string) (*workerrecords.JobStop, error) {
	return nil, nil
}

func (s secondReadFailingWorkers) WorkerRounds(context.Context, string) ([]workerrecords.Round, []workerrecords.Message, error) {
	return nil, nil, s.roundsErr
}

func (s secondReadFailingWorkers) WorkerTouchedPaths(context.Context, string) ([]layeredfs.QualifiedPath, bool, error) {
	return nil, false, s.touchedErr
}

func (s secondReadFailingWorkers) MessageStates(context.Context, string) (map[int64]workerrecords.MessageState, error) {
	return nil, nil
}

func (s secondReadFailingWorkers) Reservations(context.Context, string) ([]api.BoardReservationEntry, error) {
	return nil, nil
}
