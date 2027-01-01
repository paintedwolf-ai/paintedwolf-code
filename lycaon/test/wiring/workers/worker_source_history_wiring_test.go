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
	"time"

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

func (m *workerScriptMock) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if !wiring.SchemaHasTool(req.Tools, "complete_leg") {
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

type workerHistoryResult struct {
	Mode     string `json:"mode"`
	Recorded bool   `json:"recorded"`
	Note     string `json:"note"`
	Branch   string `json:"branch"`
	Since    *struct {
		Ordinal int64 `json:"ordinal"`
	} `json:"since"`
	Files         []workerHistoryRow `json:"files"`
	BaseVersionID string             `json:"base_version_id"`
	VersionID     string             `json:"version_id"`
	State         string             `json:"state"`
	Unrecorded    bool               `json:"unrecorded"`
	Diff          string             `json:"diff"`
}

type workerHistoryRow struct {
	Path       string `json:"path"`
	Op         string `json:"op"`
	Actor      string `json:"actor"`
	At         string `json:"at"`
	VersionID  string `json:"version_id"`
	Unrecorded bool   `json:"unrecorded"`
}

func decodeWorkerHistory(t *testing.T, results map[string]string, callID string) workerHistoryResult {
	t.Helper()
	raw, ok := results[callID]
	if !ok {
		t.Fatalf("no result for %s in %v", callID, results)
	}
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end < start {
		t.Fatalf("%s result = %q, want a JSON body", callID, raw)
	}
	var result workerHistoryResult
	testutil.FailErr(t, "decode "+callID, json.Unmarshal([]byte(raw[start:end+1]), &result))
	return result
}

func historyCall(id string, args map[string]any) api.ToolCall {
	return api.ToolCall{ID: id, Name: "source_history", Args: args}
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
		ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "source-history-test",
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

func TestSourceHistoryACOV04WriteWorkerWindowIsItsWholeBranch(t *testing.T) {
	jobID, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("write", `printf 'package main\n// edited\n' > main.go`),
		historyCall("overview", map[string]any{}),
	)
	overview := decodeWorkerHistory(t, results, "overview")
	if !overview.Recorded || overview.Since == nil || overview.Since.Ordinal != 0 || overview.Branch != jobID {
		t.Fatalf("overview = %+v, want recorded from ordinal 0 on branch %s", overview, jobID)
	}
	if len(overview.Files) != 1 || overview.Files[0].Path != "main.go" || overview.Files[0].Actor != "you" {
		t.Fatalf("rows = %+v, want the worker's own write and no coordinator change", overview.Files)
	}
}

func TestSourceHistoryACOV15WorkerWithNothingToShow(t *testing.T) {
	t.Run("write worker before its first write", func(t *testing.T) {
		jobID, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
			api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
			historyCall("overview", map[string]any{}),
		)
		overview := decodeWorkerHistory(t, results, "overview")
		// The comparison ran and found nothing: a broken one would add its own note.
		const noRows = "the ledger recorded nothing on your branch this session; a file it never tracked may still have changed"
		if !overview.Recorded || overview.Branch != jobID || len(overview.Files) != 0 || overview.Note != noRows {
			t.Fatalf("overview = %+v, want recorded, no rows and only the empty-list note on branch %s", overview, jobID)
		}
	})
	t.Run("read-scoped worker on the trunk", func(t *testing.T) {
		_, results := runWorkerScript(t, orchestration.ProfileRepoResearcher, &api.TaskScope{Mode: api.TaskScopeModeRead},
			historyCall("overview", map[string]any{}),
			historyCall("diff", map[string]any{"path": "main.go", "mode": "diff"}),
		)
		// Every round starts from a checkpoint, so even a read worker on the
		// trunk has a recorded window; it holds nothing.
		overview := decodeWorkerHistory(t, results, "overview")
		if !overview.Recorded || len(overview.Files) != 0 || overview.Since == nil {
			t.Fatalf("overview = %+v, want a recorded window with nothing in it", overview)
		}
		// A path the ledger never tracked has unknown provenance, not "unchanged".
		diff := decodeWorkerHistory(t, results, "diff")
		if diff.Recorded || len(diff.Files) != 0 || diff.Note == "" {
			t.Fatalf("diff = %+v, want unknown provenance with a note", diff)
		}
	})
}

func TestSourceHistoryACDF14WriteWorkerDiffStartsAtTheBranchPreimage(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("write", `printf 'package main\n// edited\n' > main.go`),
		historyCall("diff", map[string]any{"path": "main.go", "mode": "diff"}),
	)
	diff := decodeWorkerHistory(t, results, "diff")
	if !diff.Recorded || diff.BaseVersionID == "" || diff.VersionID == "" || diff.BaseVersionID == diff.VersionID {
		t.Fatalf("diff = %+v, want the branch pre-image against head", diff)
	}
	var added []string
	for line := range strings.SplitSeq(diff.Diff, "\n") {
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			added = append(added, line)
		}
		if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			t.Fatalf("diff removed %q from the pre-image: %q", line, diff.Diff)
		}
	}
	if len(added) != 1 || added[0] != "+ // edited" {
		t.Fatalf("added lines = %q in %q, want the worker's one line", added, diff.Diff)
	}
}

// generatorCall runs an external program, which leaves no ledger row on a worker
// branch: it creates gen.txt, rewrites main.go and removes obsolete.go.
func generatorCall(id string) api.ToolCall {
	return commandCall(id, `external -- /bin/sh -c 'printf "generated\n" > gen.txt; printf "package main\n// generated\n" > main.go; rm obsolete.go'`)
}

func unrecordedRow(t *testing.T, rows []workerHistoryRow, path, op string) {
	t.Helper()
	for _, row := range rows {
		if row.Path != path {
			continue
		}
		if !row.Unrecorded || row.Op != op || row.Actor != "" || row.At != "" || row.VersionID != "" {
			t.Fatalf("row %+v, want unrecorded %s with no actor, time or version", row, op)
		}
		return
	}
	t.Fatalf("rows = %+v, missing %s", rows, path)
}

func TestSourceHistoryACOV18ExternalProgramChangesAppearUnrecorded(t *testing.T) {
	jobID, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		generatorCall("generate"),
		historyCall("overview", map[string]any{}),
	)
	overview := decodeWorkerHistory(t, results, "overview")
	if !overview.Recorded || overview.Branch != jobID || len(overview.Files) != 3 {
		t.Fatalf("overview = %+v, want three rows on branch %s", overview, jobID)
	}
	unrecordedRow(t, overview.Files, "gen.txt", "create")
	unrecordedRow(t, overview.Files, "main.go", "write")
	unrecordedRow(t, overview.Files, "obsolete.go", "delete")
}

func TestSourceHistoryACOV20PathWithALedgerRowIsNotDuplicated(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("write", `printf 'package main\n// edited\n' > main.go`),
		generatorCall("generate"),
		historyCall("overview", map[string]any{}),
	)
	overview := decodeWorkerHistory(t, results, "overview")
	seen := map[string]int{}
	for _, row := range overview.Files {
		seen[row.Path]++
		if row.Path == "main.go" && (row.Unrecorded || row.Actor != "you" || row.VersionID == "") {
			t.Fatalf("main.go row = %+v, want the ledger's own row", row)
		}
	}
	if seen["main.go"] != 1 || seen["gen.txt"] != 1 || seen["obsolete.go"] != 1 {
		t.Fatalf("rows = %+v, want one row per path", overview.Files)
	}
}

func TestSourceHistoryACDF15DefaultDiffOnAnUnrecordedFile(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		generatorCall("generate"),
		historyCall("created", map[string]any{"path": "gen.txt", "mode": "diff"}),
		historyCall("modified", map[string]any{"path": "main.go", "mode": "diff"}),
		historyCall("deleted", map[string]any{"path": "obsolete.go", "mode": "diff"}),
	)
	for _, c := range []struct {
		call, state string
		added, gone []string
	}{
		{call: "created", added: []string{"+ generated"}},
		{call: "modified", added: []string{"+ // generated"}},
		{call: "deleted", state: "absent", gone: []string{"- package obsolete"}},
	} {
		diff := decodeWorkerHistory(t, results, c.call)
		if diff.Recorded || !diff.Unrecorded || diff.BaseVersionID != "" || diff.VersionID != "" || diff.State != c.state {
			t.Fatalf("%s = %+v, want an unrecorded diff with no versions and state %q", c.call, diff, c.state)
		}
		var added, gone []string
		for line := range strings.SplitSeq(diff.Diff, "\n") {
			switch {
			case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			case strings.HasPrefix(line, "+"):
				added = append(added, line)
			case strings.HasPrefix(line, "-"):
				gone = append(gone, line)
			}
		}
		if !slices.Equal(added, c.added) || !slices.Equal(gone, c.gone) {
			t.Fatalf("%s added %q removed %q in %q, want %q and %q", c.call, added, gone, diff.Diff, c.added, c.gone)
		}
	}
}

func TestSourceHistoryACDF16DiffShowsTheGeneratorsRewriteOfARecordedFile(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("write", `printf 'package main\n// edited\n' > main.go`),
		generatorCall("generate"),
		historyCall("overview", map[string]any{}),
		historyCall("diff", map[string]any{"path": "main.go", "mode": "diff"}),
	)
	diff := decodeWorkerHistory(t, results, "diff")
	if !diff.Recorded || diff.Unrecorded || diff.BaseVersionID == "" || diff.VersionID != "" || diff.Note == "" {
		t.Fatalf("diff = %+v, want the recorded baseline, no live version and a note", diff)
	}
	if !strings.Contains(diff.Diff, "// generated") || strings.Contains(diff.Diff, "// edited") {
		t.Fatalf("diff = %q, want the generator's line and not the replaced native one", diff.Diff)
	}
	overview := decodeWorkerHistory(t, results, "overview")
	for _, row := range overview.Files {
		if row.Path == "main.go" && (row.Unrecorded || row.Actor != "you" || row.VersionID == "") {
			t.Fatalf("main.go row = %+v, want its ledger facts", row)
		}
	}
}

// A FIFO has no writer, so a blocking open in the diff would never return.
func TestSourceHistoryACDF17SpecialFileAnswersWithANote(t *testing.T) {
	runWithDeadline := func(t *testing.T, pipeRel string, script ...api.ToolCall) map[string]string {
		t.Helper()
		mock := &workerScriptMock{script: script, results: map[string]string{}}
		h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
		ctx := context.Background()
		dir := t.TempDir()
		wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
		testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
		parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
		testutil.FailErr(t, "create parent", err)
		task := api.WorkerTask{
			ParentSessionID: parent.ID, Prompt: "Inspect special files.", Brief: "fixture",
			AgentType: orchestration.ProfileImplementer, Scope: writeScope(),
		}
		testutil.FailErr(t, "worker defaults", worker.ApplyEnqueueDefaults(
			&task, project.ProjectScope{ProjectID: parent.ProjectID, WorkspacePath: dir}, worker.DefaultWorkersConfig(),
		))
		_, err = h.Workers.Queue.Enqueue(ctx, task)
		testutil.FailErr(t, "enqueue worker", err)
		claimed, err := h.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID: parent.ProjectID, ExecutionTarget: api.ExecutionTargetLocal, ClaimedBy: "source-history-fifo-test",
		})
		testutil.FailErr(t, "claim worker", err)
		execDone := make(chan error, 1)
		go func() {
			_, execErr := wiring.WiringWorkerExecutor(h).Execute(ctx, *claimed, worker.RunContextForTask(*claimed, dir))
			execDone <- execErr
		}()
		select {
		case execErr := <-execDone:
			testutil.FailErr(t, "worker Execute", execErr)
		case <-time.After(30 * time.Second):
			t.Fatal("source_history blocked on FIFO open past 30s deadline")
		}
		job, ok := h.Workers.Tasks.Get(claimed.ID)
		if !ok || job.WorkspaceRoot == "" {
			t.Fatalf("job %s missing workspace root after Execute: %+v", claimed.ID, job)
		}
		info, err := os.Lstat(filepath.Join(job.WorkspaceRoot, pipeRel))
		testutil.FailErr(t, "lstat FIFO pipe "+pipeRel, err)
		if info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("%s mode = %v, want named pipe (FIFO)", pipeRel, info.Mode())
		}
		mock.mu.Lock()
		defer mock.mu.Unlock()
		return mock.results
	}

	t.Run("new_pipe_without_base", func(t *testing.T) {
		results := runWithDeadline(t, "pipe",
			api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
			commandCall("fifo", `external -- /bin/sh -c 'mkfifo pipe'`),
			historyCall("overview", map[string]any{}),
			historyCall("diff", map[string]any{"path": "pipe", "mode": "diff"}),
		)
		overview := decodeWorkerHistory(t, results, "overview")
		for _, row := range overview.Files {
			if row.Path == "pipe" {
				t.Fatalf("overview unexpectedly listed new pipe: %+v", row)
			}
		}
		diff := decodeWorkerHistory(t, results, "diff")
		t.Logf("new pipe diff = %+v", diff)
		if diff.Recorded || diff.Unrecorded || diff.Diff != "" || diff.Note == "" {
			t.Fatalf("diff = %+v, want no recorded change with a note and no text", diff)
		}
	})

	t.Run("pipe_replaces_base_file", func(t *testing.T) {
		results := runWithDeadline(t, "main.go",
			api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
			commandCall("fifo", `external -- /bin/sh -c 'rm main.go && mkfifo main.go'`),
			historyCall("overview", map[string]any{}),
			historyCall("diff", map[string]any{"path": "main.go", "mode": "diff"}),
		)
		unrecordedRow(t, decodeWorkerHistory(t, results, "overview").Files, "main.go", "delete")
		diff := decodeWorkerHistory(t, results, "diff")
		t.Logf("replaced pipe diff = %+v", diff)
		if !diff.Unrecorded || diff.State != "absent" || !strings.Contains(diff.Diff, "package main") {
			t.Fatalf("diff = %+v, want unrecorded deletion of replaced base file without blocking", diff)
		}
	})
}

// Through the real branch mapping and evidence store, a credential file's diff
// marks the worker's session as exposed.
func TestSourceHistoryACDF19CredentialDiffMarksTheWorkersSession(t *testing.T) {
	jobID, results, h := runWorkerScriptOnHarness(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("generate", `external -- /bin/sh -c 'printf "TOKEN=generated-value\n" > .env'`),
		historyCall("diff", map[string]any{"path": ".env", "mode": "diff"}),
	)
	diff := decodeWorkerHistory(t, results, "diff")
	if !strings.Contains(diff.Diff, "TOKEN") {
		t.Fatalf("diff = %+v, want the file's text", diff)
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

func TestSourceHistoryACDF20NativeCreateThenProgramDeleteIsAbsent(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("write", `printf 'scratch\n' > tmp.txt`),
		commandCall("remove", `external -- /bin/sh -c 'rm tmp.txt'`),
		historyCall("diff", map[string]any{"path": "tmp.txt", "mode": "diff"}),
	)
	diff := decodeWorkerHistory(t, results, "diff")
	if !diff.Recorded || diff.Unrecorded || diff.State != "absent" || diff.Diff != "" || diff.Note == "" {
		t.Fatalf("diff = %+v, want a recorded absent answer with a note and no text", diff)
	}
}

func TestSourceHistoryACDF21NativeMoveOnAWorkerBranch(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("move", `mv main.go moved.go`),
		historyCall("new", map[string]any{"path": "moved.go", "mode": "diff"}),
		historyCall("old", map[string]any{"path": "main.go", "mode": "diff"}),
		historyCall("overview", map[string]any{}),
	)
	moved := decodeWorkerHistory(t, results, "new")
	if !moved.Recorded || moved.Unrecorded || moved.Diff != "" || moved.Note == "" {
		t.Fatalf("new name = %+v, want a recorded empty diff with a note", moved)
	}
	old := decodeWorkerHistory(t, results, "old")
	if !old.Recorded || old.Unrecorded || old.State != "absent" {
		t.Fatalf("old name = %+v, want recorded and absent", old)
	}
	overview := decodeWorkerHistory(t, results, "overview")
	if len(overview.Files) != 1 || overview.Files[0].Path != "moved.go" || overview.Files[0].Unrecorded {
		t.Fatalf("rows = %+v, want the ledger's one row", overview.Files)
	}
}

// An unedited descendant of a moved directory is covered by the move; a file a
// program wrote or changed there keeps its row, so nothing generated is hidden.
func TestSourceHistoryACOV21DirectoryMoveOnAWorkerBranch(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		commandCall("move", `mv pkg lib`),
		commandCall("generate", `external -- /bin/sh -c 'printf "package pkg // changed\n" > lib/two.go; printf "generated\n" > lib/gen.txt'`),
		historyCall("overview", map[string]any{}),
		historyCall("unedited", map[string]any{"path": "lib/one.go", "mode": "diff"}),
		historyCall("changed", map[string]any{"path": "lib/two.go", "mode": "diff"}),
		historyCall("source", map[string]any{"path": "pkg/one.go", "mode": "diff"}),
	)
	rows := map[string]workerHistoryRow{}
	for _, row := range decodeWorkerHistory(t, results, "overview").Files {
		rows[row.Path] = row
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %+v, want lib, lib/gen.txt and both sides of lib/two.go", rows)
	}
	if row, ok := rows["lib"]; !ok || row.Unrecorded {
		t.Fatalf("rows = %+v, want the move's recorded row", rows)
	}
	unrecordedRow(t, decodeWorkerHistory(t, results, "overview").Files, "lib/gen.txt", "create")
	unrecordedRow(t, decodeWorkerHistory(t, results, "overview").Files, "lib/two.go", "create")
	unrecordedRow(t, decodeWorkerHistory(t, results, "overview").Files, "pkg/two.go", "delete")

	unedited := decodeWorkerHistory(t, results, "unedited")
	if !unedited.Recorded || unedited.Unrecorded || unedited.Diff != "" || unedited.Note == "" {
		t.Fatalf("unedited = %+v, want a recorded empty diff with a note", unedited)
	}
	changed := decodeWorkerHistory(t, results, "changed")
	if !strings.Contains(changed.Diff, "- package pkg // two.go") || !strings.Contains(changed.Diff, "+ package pkg // changed") {
		t.Fatalf("changed = %+v, want the moved file's baseline against the live file", changed)
	}
	source := decodeWorkerHistory(t, results, "source")
	if !source.Recorded || source.Unrecorded || source.State != "absent" {
		t.Fatalf("source = %+v, want recorded and absent", source)
	}
}

// The baseline at a move's source decides the base, so what a program did before
// the move stays visible.
func TestSourceHistoryACDF21MoveKeepsWhatAProgramDidBeforeIt(t *testing.T) {
	_, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		generatorCall("generate"),
		commandCall("move edited", `mv main.go moved.go`),
		commandCall("move generated", `mv gen.txt moved.txt`),
		historyCall("edited", map[string]any{"path": "moved.go", "mode": "diff"}),
		historyCall("generated", map[string]any{"path": "moved.txt", "mode": "diff"}),
	)
	edited := decodeWorkerHistory(t, results, "edited")
	if !edited.Recorded || edited.Unrecorded || !strings.Contains(edited.Diff, "+ // generated") {
		t.Fatalf("edited = %+v, want the program's edit against the baseline", edited)
	}
	generated := decodeWorkerHistory(t, results, "generated")
	if !generated.Recorded || generated.Unrecorded || !strings.Contains(generated.Diff, "(absent)") || !strings.Contains(generated.Diff, "+ generated") {
		t.Fatalf("generated = %+v, want the file shown as created", generated)
	}
}

type workerSourceFileRow struct {
	Path              string  `json:"path"`
	Branch            *string `json:"branch"`
	TipState          *string `json:"tip_state"`
	LastActor         *string `json:"last_actor"`
	ChangeCount       int64   `json:"change_count"`
	Unrecorded        int64   `json:"unrecorded"`
	Settled           int64   `json:"settled"`
	CurrentVersionID  *string `json:"current_version_id"`
	HeadVersionID     *string `json:"head_version_id"`
	BaselineVersionID *string `json:"baseline_version_id"`
}

func decodeWorkerSourceFiles(t *testing.T, results map[string]string, callID string) []workerSourceFileRow {
	t.Helper()
	raw, ok := results[callID]
	if !ok {
		t.Fatalf("no result for %s in %v", callID, results)
	}
	start, end := strings.Index(raw, "{"), strings.LastIndex(raw, "}")
	if start < 0 || end < start {
		t.Fatalf("%s result = %q, want a JSON envelope", callID, raw)
	}
	var env struct {
		Stdout string `json:"stdout"`
	}
	testutil.FailErr(t, "decode "+callID+" envelope", json.Unmarshal([]byte(raw[start:end+1]), &env))
	var rows []workerSourceFileRow
	testutil.FailErr(t, "decode "+callID+" stdout "+env.Stdout, json.Unmarshal([]byte(strings.TrimSpace(env.Stdout)), &rows))
	return rows
}

func TestSourceFilesUnrecordedMatchesSourceHistory(t *testing.T) {
	jobID, results := runWorkerScript(t, orchestration.ProfileImplementer, writeScope(),
		api.ToolCall{ID: "load", Name: "request_tools", Args: map[string]any{"need": "source_history"}},
		generatorCall("generate"),
		historyCall("overview", map[string]any{}),
		commandCall("source_files", `sqlite3 -readonly -json "$db"/????????-*.db "SELECT path, branch, tip_state, last_actor, change_count, unrecorded, settled, current_version_id, head_version_id, baseline_version_id FROM source_files ORDER BY path"`),
	)
	overview := decodeWorkerHistory(t, results, "overview")
	sqlRows := decodeWorkerSourceFiles(t, results, "source_files")

	if !overview.Recorded || overview.Branch != jobID || len(overview.Files) != 3 {
		t.Fatalf("source_history overview = %+v, want 3 unrecorded rows on branch %s", overview, jobID)
	}
	if len(sqlRows) != len(overview.Files) {
		t.Fatalf("source_files rows = %+v (%d), source_history files = %+v (%d)", sqlRows, len(sqlRows), overview.Files, len(overview.Files))
	}

	histByPath := make(map[string]workerHistoryRow, len(overview.Files))
	for _, h := range overview.Files {
		histByPath[h.Path] = h
	}
	for _, r := range sqlRows {
		h, ok := histByPath[r.Path]
		if !ok {
			t.Fatalf("source_files path %q missing from source_history (%+v); sqlRows=%+v", r.Path, overview.Files, sqlRows)
		}
		wantTip := "content"
		if h.Op == "delete" {
			wantTip = "absent"
		}
		if r.Branch == nil || *r.Branch != overview.Branch {
			t.Fatalf("path %q: source_files.branch = %v, source_history.branch = %q", r.Path, r.Branch, overview.Branch)
		}
		if (r.Unrecorded == 1) != h.Unrecorded || r.Unrecorded != 1 {
			t.Fatalf("path %q: source_files.unrecorded = %d, source_history.unrecorded = %t", r.Path, r.Unrecorded, h.Unrecorded)
		}
		if r.TipState == nil || *r.TipState != wantTip {
			t.Fatalf("path %q: source_files.tip_state = %v, want %q for source_history.op = %q", r.Path, r.TipState, wantTip, h.Op)
		}
		if r.LastActor == nil || *r.LastActor != "unknown" || h.Actor != "" {
			t.Fatalf("path %q: source_files.last_actor = %v, source_history.actor = %q", r.Path, r.LastActor, h.Actor)
		}
		if r.ChangeCount != 0 || r.Settled != 1 {
			t.Fatalf("path %q: change_count=%d settled=%d, want 0 and 1", r.Path, r.ChangeCount, r.Settled)
		}
		if r.CurrentVersionID != nil || r.HeadVersionID != nil || r.BaselineVersionID != nil || h.VersionID != "" {
			t.Fatalf("path %q: versions = (%v, %v, %v), source_history.version_id = %q", r.Path, r.CurrentVersionID, r.HeadVersionID, r.BaselineVersionID, h.VersionID)
		}
	}
}
