package coordinationrecords

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// boardWorkerHomes gives each field of a board's worker its column in workers, or the relation and column
// that hold it. derived fields repeat others in words or only serve the
// app; nothing fills MissingWork.
var boardWorkerHomes = map[string]struct {
	value    func(recordrelations.WorkersRow) any
	relation recordrelations.Name
	column   string
	derived  bool
}{
	"WorkerID":           {value: func(r recordrelations.WorkersRow) any { return r.WorkerId }},
	"Name":               {value: func(r recordrelations.WorkersRow) any { return r.Name }},
	"AgentType":          {value: func(r recordrelations.WorkersRow) any { return *r.AgentType }},
	"ChildSessionID":     {value: func(r recordrelations.WorkersRow) any { return *r.ChildSessionId }},
	"LatestJobID":        {value: func(r recordrelations.WorkersRow) any { return *r.LatestTaskId }},
	"Round":              {value: func(r recordrelations.WorkersRow) any { return int(*r.Round) }},
	"ScopeMode":          {value: scopeMode},
	"WorkspaceState":     {value: func(r recordrelations.WorkersRow) any { return *r.WorkspaceState }},
	"State":              {value: func(r recordrelations.WorkersRow) any { return r.State }},
	"Reason":             {value: func(r recordrelations.WorkersRow) any { return api.WorkerStateReason(*r.Reason) }},
	"About":              {value: func(r recordrelations.WorkersRow) any { return *r.About }},
	"ParkedReason":       {value: func(r recordrelations.WorkersRow) any { return *r.ParkedReason }},
	"ParkedUntilAt":      {value: func(r recordrelations.WorkersRow) any { return *r.ParkedUntil }},
	"UnreadMessageCount": {value: func(r recordrelations.WorkersRow) any { return int(r.UnreadMessages) }},
	"RepliesWaiting":     {value: func(r recordrelations.WorkersRow) any { return int(r.RepliesWaiting) }},
	"UpdatedAt":          {value: func(r recordrelations.WorkersRow) any { return *r.UpdatedAt }},

	"Question":          {relation: recordrelations.DecisionRequests, column: "question"},
	"ResultHandle":      {relation: recordrelations.Tasks, column: "result_ref"},
	"ResultDisposition": {relation: recordrelations.WorkerDetails, column: "disposition"},
	"ShelveReason":      {relation: recordrelations.WorkerDetails, column: "shelve_reason"},
	"ReadPaths":         {relation: recordrelations.Observations, column: "path"},
	"ReadOmitted":       {relation: recordrelations.Observations, column: "path"},
	"ChangedPaths":      {relation: recordrelations.WorkerPaths, column: "path"},
	"ChangedOmitted":    {relation: recordrelations.WorkerPaths, column: "path"},
	"Reservations":      {relation: recordrelations.PathReservations, column: "path"},

	"StateLabel":             {derived: true},
	"DispositionLabel":       {derived: true},
	"WorkspaceLabel":         {derived: true},
	"MessageHistoryRevision": {derived: true},
	"MissingWork":            {derived: true},
}

func scopeMode(r recordrelations.WorkersRow) any {
	var scope api.TaskScope
	if r.Scope == nil || json.Unmarshal([]byte(*r.Scope), &scope) != nil {
		return nil
	}
	return string(scope.Mode)
}

// Every field of a worker on the board has a home among the relations, and the ones in workers hold the
// board's value.
func TestEachWorkerFieldOfTheBoardHasItsValueInARelation(t *testing.T) {
	worker := api.BoardWorker{
		WorkerID: "w-1", Name: "scout", AgentType: "implement", ChildSessionID: "child-1", LatestJobID: "job-3", Round: 3,
		ScopeMode: "write", WorkspaceState: "retained", State: api.WorkerStateAsking, Reason: "approval_wait", About: "read the parser",
		ParkedReason: "waits for the build", ParkedUntilAt: "2026-12-22T03:00:00Z", UnreadMessageCount: 2, RepliesWaiting: 1,
		UpdatedAt: "2026-12-22T00:05:00Z",
	}
	src := &stubWorkerSource{
		workers: []api.BoardWorker{worker},
		records: []workerrecords.Worker{{ID: "w-1", Name: "scout", ScopeMode: "write", NextRoundOrdinal: 4, CreatedAt: "2026-12-22T00:00:00Z"}},
		tasks: []api.WorkerTask{{
			ID: "job-3", WorkerRecordID: "w-1", WorkerName: "scout",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"parser/**"}},
		}},
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "chat", Workers: src})
	rows, gaps, err := readers.Workers(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read workers", err)
	if len(rows) != 1 || len(gaps) != 0 {
		t.Fatalf("rows=%d gaps=%+v, want the one worker", len(rows), gaps)
	}
	board := reflect.ValueOf(worker)
	for i := range board.NumField() {
		field := board.Type().Field(i).Name
		home, ok := boardWorkerHomes[field]
		switch {
		case !ok:
			t.Errorf("%s has no home", field)
		case home.value != nil:
			if board.Field(i).IsZero() {
				t.Errorf("%s is empty here, so nothing is compared", field)
			} else if got, want := home.value(rows[0]), board.Field(i).Interface(); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: the row has %v, the board %v", field, got, want)
			}
		case home.relation != "":
			relation, found := recordrelations.Lookup(string(home.relation))
			if !found || !slices.Contains(relation.Columns, home.column) {
				t.Errorf("%s: %s has no column %s", field, home.relation, home.column)
			}
		case !home.derived:
			t.Errorf("%s names neither a value nor a relation", field)
		}
	}
}

type fixedRuns struct {
	WorkflowRunSource
	runs []api.WorkflowRun
}

func (f fixedRuns) Runs(context.Context, string) ([]api.WorkflowRun, error) { return f.runs, nil }

type fixedCosts struct{ summary api.CostSummary }

func (f fixedCosts) Summary(context.Context, api.CostScope, string, string) (api.CostSummary, error) {
	return f.summary, nil
}

// The run and the costs that the board shows are the values of their relations.
func TestTheBoardsRunAndCostsAreInTheirRelations(t *testing.T) {
	parent := "run-0"
	run := api.WorkflowRun{
		ID: "run-1", WorkflowID: "review", WorkflowVersion: "2.0.0", ParentRunID: &parent, CurrentPhase: "plan", Revision: 7,
		BlueprintPath: "blueprints/auth.md", PauseReason: "asked", AttachPolicy: "session_create", StartMessageID: "m-1", EndMessageID: "m-9",
		Failure: &api.WorkflowFailure{Code: "stopped", Message: "no report", Phase: "plan", Stage: "exit", Retryable: true},
	}
	part := func(n int64) api.CostBreakdown {
		return api.CostBreakdown{
			EstimatedNanoUsd: n, TaskCount: int(n) + 1,
			TokenTotals:  api.TokenTotals{Prompt: int(n) + 2, Completion: int(n) + 3, CacheRead: int(n) + 4, CacheWrite: int(n) + 5},
			CacheSavings: &api.CacheSavings{EstimatedNanoUsd: n + 6, UnpricedTokens: int(n) + 7},
		}
	}
	refresh := part(40)
	costs := api.CostSummary{
		EstimatedNanoUsd: 100, EstimateCoverage: api.CostEstimateLowerBound, UnpricedTokens: 1, UnknownCalls: 2, UnknownChargedCalls: 3,
		HostMeasuredTokens: 4, Coordinator: part(10), Workers: part(20), Summarizer: part(30), CacheRefresh: &refresh,
	}
	readers := &recordrelations.Readers{}
	Bind(readers, Deps{SessionID: "chat", WorkflowRuns: fixedRuns{runs: []api.WorkflowRun{run}}, Costs: fixedCosts{costs}})

	runs, _, err := readers.WorkflowRunDetails(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read runs", err)
	one := int64(1)
	want := recordrelations.WorkflowRunDetailsRow{
		Id: run.ID, WorkflowId: run.WorkflowID, WorkflowVersion: run.WorkflowVersion, CurrentPhase: &run.CurrentPhase, ParentRunId: &parent,
		Revision: run.Revision, PauseReason: &run.PauseReason, AttachPolicy: &run.AttachPolicy, BlueprintPath: &run.BlueprintPath,
		StartMessageId: &run.StartMessageID, EndMessageId: &run.EndMessageID, FailureCode: &run.Failure.Code, FailurePhase: &run.Failure.Phase,
		FailureStage: &run.Failure.Stage, FailureRetryable: &one, FailureMessage: &run.Failure.Message, RowUntrusted: true,
	}
	if len(runs) != 1 || !reflect.DeepEqual(runs[0], want) {
		t.Errorf("the run is %+v, want %+v", runs, want)
	}

	rows, _, err := readers.Costs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read costs", err)
	parts := map[string]recordrelations.CostsRow{}
	for _, row := range rows {
		parts[row.Part] = row
	}
	total := parts["total"]
	if total.EstimatedNanoUsd != 100 || *total.EstimateCoverage != string(costs.EstimateCoverage) || *total.UnpricedTokens != 1 ||
		*total.UnknownCalls != 2 || *total.UnknownChargedCalls != 3 || *total.HostMeasuredTokens != 4 {
		t.Errorf("the total is %+v", total)
	}
	for name, board := range map[string]api.CostBreakdown{
		"coordinator": costs.Coordinator, "workers": costs.Workers, "summarizer": costs.Summarizer, "cache_refresh": refresh,
	} {
		row, ok := parts[name]
		if !ok {
			t.Errorf("no row for %s", name)
			continue
		}
		if row.EstimatedNanoUsd != board.EstimatedNanoUsd || row.PromptTokens != int64(board.TokenTotals.Prompt) ||
			row.CompletionTokens != int64(board.TokenTotals.Completion) || row.CacheReadTokens != int64(board.TokenTotals.CacheRead) ||
			row.CacheWriteTokens != int64(board.TokenTotals.CacheWrite) || row.CacheSavingsNanoUsd == nil ||
			*row.CacheSavingsNanoUsd != board.CacheSavings.EstimatedNanoUsd || *row.CacheUnpricedTokens != int64(board.CacheSavings.UnpricedTokens) {
			t.Errorf("%s is %+v, the board has %+v", name, row, board)
		}
		if name != "coordinator" && (row.TaskCount == nil || *row.TaskCount != int64(board.TaskCount)) {
			t.Errorf("%s has %v tasks, the board %d", name, row.TaskCount, board.TaskCount)
		}
	}
}
