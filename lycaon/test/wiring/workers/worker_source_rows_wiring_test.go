package workers

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/test/wiring"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerScriptMock plays one worker's tool calls in order and keeps each result.
type workerScriptMock struct {
	mu      sync.Mutex
	script  []api.ToolCall
	next    int
	results map[string]string
}

func (m *workerScriptMock) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if workercontext.Job(ctx) == "" {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, message := range req.Messages {
		if message.Role == api.MessageRoleTool && message.ToolResult != nil {
			m.results[message.ToolResult.ToolCallID] = message.ToolResult.Content
		}
	}
	if m.next >= len(m.script) {
		return &modelcall.Completion{Content: "Done."}, nil
	}
	call := m.script[m.next]
	m.next++
	return &modelcall.Completion{ToolCalls: []api.ToolCall{call}}, nil
}

func (m *workerScriptMock) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	completion, err := m.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: completion.Content, ToolCalls: completion.ToolCalls, Done: true}
	close(ch)
	return ch, nil
}

func commandCall(id, source string) api.ToolCall {
	return api.ToolCall{ID: id, Name: "command", Args: map[string]any{"command": source}}
}

// runWorkerScript drives a worker through the queue and the real executor: no
// fixture step creates its session, its checkpoint or its branch.
func runWorkerScript(t *testing.T, agentType string, scope *api.TaskScope, script ...api.ToolCall) (string, map[string]string) {
	t.Helper()
	jobID, results, _ := runWorkerScriptOnHarness(t, agentType, scope, script...)
	return jobID, results
}

func runWorkerScriptOnHarness(t *testing.T, agentType string, scope *api.TaskScope, script ...api.ToolCall) (string, map[string]string, *wiring.Harness) {
	t.Helper()
	mock := &workerScriptMock{script: script, results: map[string]string{}}
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
	ctx := context.Background()
	dir := t.TempDir()
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "seed obsolete.go", os.WriteFile(filepath.Join(dir, "obsolete.go"), []byte("package obsolete\n"), 0o644))
	testutil.FailErr(t, "mkdir pkg", os.Mkdir(filepath.Join(dir, "pkg"), 0o755))
	for _, name := range []string{"one.go", "two.go"} {
		testutil.FailErr(t, "seed "+name, os.WriteFile(filepath.Join(dir, "pkg", name), []byte("package pkg // "+name+"\n"), 0o644))
	}
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent", err)

	ledger := sourceledger.New(h.DB, t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { testutil.FailErr(t, "close source ledger", ledger.Snapshots.Close()) })
	testutil.FailErr(t, "record a coordinator change", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: parent.WorkspaceRootID, Path: "coordinator.go"},
		ProjectID:      parent.ProjectID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: parent.ID, Turn: 1, OperationID: "coordinator-change", After: []byte("package coordinator\n"),
	}))

	task := api.WorkerTask{
		ParentSessionID: parent.ID, Prompt: "Change main.go.", Brief: "fixture", AgentType: agentType, Scope: scope,
	}
	testutil.FailErr(t, "worker defaults", worker.ApplyEnqueueDefaults(
		&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig(),
	))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "source-rows-test",
	})
	testutil.FailErr(t, "claim worker", err)
	_, err = wiring.WiringWorkerExecutor(h).Execute(ctx, *claimed, worker.RunContextForTask(*claimed, dir))
	if err != nil {
		t.Fatalf("worker Execute: %v; results so far: %v", err, mock.results)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	return jobID, mock.results, h
}

func writeScope() *api.TaskScope {
	return &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}
}

// historyQuery asks the folder's database and ends with a row of its own, so an
// empty answer is told from a query that failed.
func historyQuery(id, query string) api.ToolCall {
	return commandCall(id, `sqlite3 -readonly "$db"/????????-*.db "`+query+`; SELECT 'end'"`)
}

func changedFiles(id string) api.ToolCall {
	return historyQuery(id, "SELECT path || ' ' || last_actor || ' ' || unrecorded FROM source_files ORDER BY path")
}

func sinceStart(path string) api.ToolCall {
	return historyQuery(path, "SELECT op || text FROM source_diff('"+path+"', 'baseline', 'head')")
}

func queriedRows(t *testing.T, results map[string]string, callID string) []string {
	t.Helper()
	raw := results[callID]
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end < start {
		t.Fatalf("%s = %q, want a command result", callID, raw)
	}
	var result struct {
		Stdout string `json:"stdout"`
	}
	testutil.FailErr(t, "decode "+callID, json.Unmarshal([]byte(raw[start:end+1]), &result))
	rows := strings.Split(strings.TrimSpace(result.Stdout), "\n")
	if rows[len(rows)-1] != "end" {
		t.Fatalf("%s did not answer: %s", callID, raw)
	}
	return rows[:len(rows)-1]
}

// generatorCall runs an external program, which leaves no record on a worker's
// branch: it creates gen.txt, rewrites main.go and removes obsolete.go.
func generatorCall(id string) api.ToolCall {
	return commandCall(id, `external -- /bin/sh -c 'printf "generated\n" > gen.txt; printf "package main\n// generated\n" > main.go; rm obsolete.go'`)
}

// A worker's folder database says what became of its folder since it began,
// whether the worker, its moves or a program without a record did it.
func TestAWorkersDatabaseComparesItsFolderWithItsStart(t *testing.T) {
	edit := commandCall("edit", `printf 'package main\n// edited\n' > main.go`)
	for name, tc := range map[string]struct {
		changes []api.ToolCall
		files   []string
		diffs   map[string]string
	}{
		"nothing": {diffs: map[string]string{"main.go": ""}},
		"its own edit": {
			changes: []api.ToolCall{edit},
			files:   []string{"main.go you 0"},
			diffs:   map[string]string{"main.go": "+// edited"},
		},
		"a program over its own edit": {
			changes: []api.ToolCall{edit, generatorCall("generate")},
			files:   []string{"gen.txt unknown 1", "main.go you 0", "obsolete.go unknown 1"},
			diffs:   map[string]string{"gen.txt": "+generated", "main.go": "+// generated", "obsolete.go": "-package obsolete"},
		},
		"moved after a program": {
			changes: []api.ToolCall{generatorCall("generate"), commandCall("move edited", "mv main.go moved.go"), commandCall("move generated", "mv gen.txt moved.txt")},
			diffs:   map[string]string{"moved.go": "+// generated", "moved.txt": "+generated"},
		},
		"a moved folder": {
			changes: []api.ToolCall{
				commandCall("move", "mv pkg lib"),
				commandCall("generate", `external -- /bin/sh -c 'printf "package pkg // changed\n" > lib/two.go; printf "generated\n" > lib/gen.txt'`),
			},
			files: []string{"lib you 0", "lib/gen.txt unknown 1", "lib/two.go unknown 1", "pkg/two.go unknown 1"},
			diffs: map[string]string{"lib/one.go": "", "lib/two.go": "-package pkg // two.go +package pkg // changed"},
		},
		"created and removed": {
			changes: []api.ToolCall{commandCall("write", `printf 'scratch\n' > tmp.txt`), commandCall("remove", "external -- /bin/sh -c 'rm tmp.txt'")},
			diffs:   map[string]string{"tmp.txt": ""},
		},
		// Nothing writes to the pipe, so reading it would never return.
		"a pipe in place of a file": {
			changes: []api.ToolCall{commandCall("pipe", "external -- /bin/sh -c 'rm main.go && mkfifo main.go'")},
			files:   []string{"main.go unknown 1"},
			diffs:   map[string]string{"main.go": "-package main"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			script := append(slices.Clone(tc.changes), changedFiles("files"))
			for path := range tc.diffs {
				script = append(script, sinceStart(path))
			}
			_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(), script...)
			if got := queriedRows(t, results, "files"); tc.files != nil && !slices.Equal(got, tc.files) {
				t.Errorf("files = %q, want %q", got, tc.files)
			}
			for path, want := range tc.diffs {
				if got := strings.Join(queriedRows(t, results, path), " "); got != want {
					t.Errorf("%s = %q, want %q", path, got, want)
				}
			}
		})
	}
}

// Through the real branch mapping and evidence store, a credential file's text
// marks the worker's session as exposed.
func TestACredentialInADiffMarksTheWorkersSession(t *testing.T) {
	jobID, results, h := runWorkerScriptOnHarness(t, orchestration.ProfileImplementer, writeScope(),
		commandCall("generate", `external -- /bin/sh -c 'printf "TOKEN=generated-value\n" > .env'`),
		sinceStart(".env"),
	)
	if rows := queriedRows(t, results, ".env"); len(rows) != 1 || !strings.Contains(rows[0], "TOKEN") {
		t.Fatalf("diff = %q, want the file's text", rows)
	}
	job, ok := h.Workers.Tasks.Get(jobID)
	if !ok || job.ChildSessionID == "" {
		t.Fatalf("job = %+v, want its child session", job)
	}
	exposed, err := h.Store.Evidence.SessionSecretExposure(context.Background(), job.ChildSessionID)
	testutil.FailErr(t, "secret exposure", err)
	if !exposed {
		t.Fatal("the worker's session is not marked as exposed")
	}
}
