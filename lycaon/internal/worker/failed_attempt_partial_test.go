package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTerminalWorkerFailureRetainsCommittedFindings(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID, "living-parent")
	id, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{Prompt: "review", Brief: "fixture", ParentSessionID: "living-parent", AgentType: "reviewer", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue", err)
	store := findings.NewSQLStore(q.store.db)
	handler := reporting.FindingsHandler(reporting.RecordFindingGates{}, store, func(context.Context, string) string { return "living-parent" })
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fixture unavailable", http.StatusBadRequest)
	}))
	defer provider.Close()
	driver := openaicompat.New("fixture", provider.URL, "", []modelinfo.Entry{{ID: "model"}})
	claim := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}
	for i := 0; i < 2; i++ {
		task, err := q.ClaimNext(t.Context(), claim)
		if err != nil || task == nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		for _, note := range []string{"first committed observation", "second committed observation"} {
			_, err := handler(t.Context(), map[string]any{"summary": note, "ref": "fixture.go:2"}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "worker-child", WorkerJobID: id}})
			testutil.FailErr(t, "commit finding", err)
		}
		_, providerErr := driver.Complete(t.Context(), modelcall.CompletionRequest{Model: "model"})
		if providerErr == nil {
			t.Fatal("provider failure absent")
		}
		var won bool
		if i == 0 {
			won, err = q.Retry(t.Context(), task, providerErr)
		} else {
			won, err = q.Fail(t.Context(), task, providerErr)
		}
		if err != nil || !won {
			t.Fatalf("attempt %d settlement won=%v err=%v", i, won, err)
		}
	}
	rows, err := store.List(t.Context(), "living-parent", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("retained finding count=%d err=%v", len(rows), err)
	}
	var result string
	testutil.FailErr(t, "read immutable result", q.store.db.QueryRowContext(t.Context(), "SELECT COALESCE(result_json,'') FROM worker_results WHERE worker_job_id=?", id).Scan(&result))
	if !strings.Contains(result, "first committed observation") || !strings.Contains(result, "incomplete") {
		t.Fatalf("two owned findings survived, terminal result=%q", result)
	}
}
