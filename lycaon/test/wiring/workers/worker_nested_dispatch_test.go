package workers

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// nestedResult runs one worker of agentType whose first call starts a worker with args
// and returns that call's recorded result and the worker's child session.
func nestedResult(t *testing.T, f *workerFlow, agentType string, args map[string]any, writePaths ...string) (*api.ToolResult, string) {
	t.Helper()
	f.scripts.Push(agentType, wiring.RecordInsert("nested-start", recordrelations.Workers, args), delivers("complete", "Done."))
	f.start("parent", agentType, "Fix the parser.", writePaths...)
	f.drain()
	child := f.worker("parent").Worker.ChildSessionID
	messages, err := f.h.Sessions.Manager.Runner.Transcript.GetMessages(f.ctx, child)
	testutil.FailErr(t, "read worker transcript", err)
	for _, m := range messages {
		if r := m.ToolResult; r != nil && r.ToolCallID == "nested-start" {
			return r, child
		}
	}
	t.Fatal("the worker's start has no recorded result")
	return nil, ""
}

func nestedJobs(t *testing.T, f *workerFlow, parentSessionID string) []api.WorkerTask {
	t.Helper()
	jobs, err := f.h.Workers.Tasks.ListBySession(f.ctx, f.sess.ProjectID, parentSessionID)
	testutil.FailErr(t, "list nested jobs", err)
	return jobs
}

func TestWorkerDispatchesNestedWorkerWherePolicyAllows(t *testing.T) {
	f := newWorkerFlow(t, "nested-allowed")
	f.seed("parser.go", "package parser\n")
	f.seed("helper.go", "package parser\n")
	result, child := nestedResult(t, f, "implementer", wiring.TaskToolArgs("implementer", "Fix the helper.", "helper.go"), "parser.go")
	if result.Outcome == api.ToolResultOutcomeRejected || len(result.Codes) != 0 {
		t.Fatalf("nested start = %s %v (%s), want an admitted dispatch", result.Outcome, result.Codes, result.Content)
	}
	jobs := nestedJobs(t, f, child)
	if len(jobs) != 1 || jobs[0].AgentType != "implementer" || jobs[0].ParentSessionID != child {
		t.Fatalf("nested jobs under the worker = %+v, want one implementer started by it", jobs)
	}
}

func TestNestedDispatchRefusalNamesTheRequestedProfile(t *testing.T) {
	f := newWorkerFlow(t, "nested-scope")
	f.seed("parser.go", "package parser\n")
	args := map[string]any{"agent_type": "implementer", "brief": map[string]any{"goal": "Fix the helper.", "done_when": []any{"The helper is fixed."}}}
	result, child := nestedResult(t, f, "implementer", args, "parser.go")
	code := policycode.TaskScopeWriteRequired
	if result.Outcome != api.ToolResultOutcomeRejected || !slices.Equal(result.Codes, []string{code.String()}) {
		t.Fatalf("nested start = %s %v, want rejected with %s", result.Outcome, result.Codes, code)
	}
	if got := (guidance.ToolResultFacts{Feedback: result.Feedback}).FeedbackFor(code).Details["agent_type"]; got != "implementer" {
		t.Fatalf("%s agent_type = %v, want the requested implementer", code, got)
	}
	if jobs := nestedJobs(t, f, child); len(jobs) != 0 {
		t.Fatalf("refused nested dispatch enqueued %+v", jobs)
	}
}

func TestReadOnlyWorkerNestedDispatchRefusedByItsProfile(t *testing.T) {
	f := newWorkerFlow(t, "nested-profile")
	f.seed("parser.go", "package parser\n")
	args := map[string]any{"agent_type": "path-explorer", "brief": map[string]any{"goal": "Map the parser.", "done_when": []any{"The parser is mapped."}}, "scope": map[string]any{"mode": "read"}}
	result, child := nestedResult(t, f, "repo-researcher", args)
	if result.Outcome != api.ToolResultOutcomeRejected || len(result.Codes) == 0 {
		t.Fatalf("nested start = %s %v, want a typed refusal", result.Outcome, result.Codes)
	}
	want, _ := agentdef.ToolProfileFor("repo-researcher")
	code := policycodetest.Resolve(t, result.Codes[0])
	if profile := (guidance.ToolResultFacts{Feedback: result.Feedback}).FeedbackFor(code).Details["profile"]; want == "" || profile != want {
		t.Fatalf("%s profile = %v, want the worker's %q", result.Codes[0], profile, want)
	}
	if jobs := nestedJobs(t, f, child); len(jobs) != 0 {
		t.Fatalf("refused nested dispatch enqueued %+v", jobs)
	}
}

func TestNestedDispatchIdentityRefusalNamesTheCallerProfile(t *testing.T) {
	f := newWorkerFlow(t, "nested-identity")
	f.seed("parser.go", "package parser\n")
	args := map[string]any{"brief": map[string]any{"goal": "Fix the helper.", "done_when": []any{"The helper is fixed."}}}
	result, child := nestedResult(t, f, "implementer", args, "parser.go")
	if result.Outcome != api.ToolResultOutcomeRejected || len(result.Codes) == 0 {
		t.Fatalf("nested start = %s %v, want a typed refusal", result.Outcome, result.Codes)
	}
	want, _ := agentdef.ToolProfileFor("implementer")
	code := policycodetest.Resolve(t, result.Codes[0])
	if profile := (guidance.ToolResultFacts{Feedback: result.Feedback}).FeedbackFor(code).Details["profile"]; want == "" || profile != want {
		t.Fatalf("%s profile = %v, want the calling worker's %q", result.Codes[0], profile, want)
	}
	if jobs := nestedJobs(t, f, child); len(jobs) != 0 {
		t.Fatalf("refused nested dispatch enqueued %+v", jobs)
	}
}
