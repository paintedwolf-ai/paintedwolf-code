package workers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/test/wiring"
)

// Whatever a start accepts in `files` and in its scope, the worker's first
// request reaches the model, with the instructions of the project folders named.
func TestEveryAcceptedAddressGetsAWorkerToItsFirstRequest(t *testing.T) {
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	model := llmtest.NewRecordingClient(scripts.Mock(&h))
	h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(model), wiring.WithoutCoordinatorLoop())
	f := workerFlowOn(t, h, "first-turn")
	f.scripts = scripts

	library, outside := t.TempDir(), t.TempDir()
	testdbseed.InsertProjectRootWithID(t, h.DB, f.sess.ProjectID, "library", library)
	own := h.Sessions.Manager.Coordinator.Assembly.ToolContext.ScratchDir(f.ctx, f.sess)
	for path, text := range map[string]string{
		filepath.Join(f.dir, "main.go"):              "package main\n",
		filepath.Join(f.dir, "nested", "AGENTS.md"):  "Rule of the nested folder",
		filepath.Join(f.dir, "written", "AGENTS.md"): "Rule named by a full path",
		filepath.Join(library, "deep", "AGENTS.md"):  "Rule of the second folder",
		filepath.Join(library, "named", "AGENTS.md"): "Rule named by a variable",
		filepath.Join(outside, "notes.md"):           "notes",
		filepath.Join(own, "first.md"):               "first",
		filepath.Join(own, "second.md"):              "second",
		filepath.Join(own, "third.md"):               "third",
		filepath.Join(own, "fourth.md"):              "fourth",
		filepath.Join(own, "folder", "fifth.md"):     "fifth",
	} {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o600))
	}
	testutil.FailErr(t, "link out", os.Symlink(outside, filepath.Join(f.dir, "leads-out")))

	handed := []string{"$scratch/first.md", "${scratch}/second.md", "@scratch/third.md", filepath.Join(own, "fourth.md"), "$scratch/folder"}
	named := []string{
		".", "main.go", "absent/new.go", "nested/*.go", "**/*.go", "main.go/part", "leads-out/notes.md", "../beside.go",
		filepath.Join(f.dir, "written", "new.go"), filepath.Join(f.dir, "written", "*.go"),
		"@library/deep/new.go", "$root_library/named/new.go", filepath.Join(library, "deep", "*.go"),
		filepath.Join(outside, "notes.md"), filepath.Join(outside, "*.md"), "/", "@nowhere/file.go", "$nowhere/file.go",
		strings.Repeat("the notes on the design and ", 20),
	}
	produced := []string{"$scratch/result.md", "${scratch}", "@scratch/*.md", "$output/result.md", "@output"}

	for _, profile := range h.AgentRegistry.List() {
		agent := profile.ID
		if agent == prompts.CoordinatorProfileID {
			continue
		}
		t.Run(agent, func(t *testing.T) {
			f.t = t
			mode := "read"
			if writes, _ := prompts.AgentMutationCapable(agent); writes {
				mode = "write"
			}
			encoded := func(value any) string {
				raw, err := json.Marshal(value)
				testutil.FailErr(t, "encode", err)
				return strings.ReplaceAll(string(raw), "'", "''")
			}
			brief := encoded(map[string]any{"goal": "Look", "done_when": []string{"Looked"}, "context_refs": slices.Concat(handed, named[:1])})
			scope := encoded(map[string]any{"mode": mode, "paths": slices.Concat(named, produced)})
			result := f.coordinatorCalls(commandCall(uuid.NewString(), "sqlite3 \"$db/records.db\" <<'SQL'\nINSERT INTO workers(name, agent_type, brief, scope, files) VALUES ('"+
				agent+"', '"+agent+"', '"+brief+"', '"+scope+"', '"+encoded(slices.Concat(handed, named))+"');\nSQL"))
			var job string
			testutil.FailErr(t, "the start was refused: "+result, h.DB.QueryRowContext(f.ctx,
				`SELECT r.job_id FROM worker_rounds r JOIN workers w ON w.id = r.worker_id WHERE w.name = ?`, agent).Scan(&job))
			f.drain()
			task, _ := h.Workers.Tasks.Get(job)
			if task == nil || task.ChildSessionID == "" {
				t.Fatalf("the worker has no chat: %+v", task)
			}
			for _, request := range model.AllRequests() {
				if request.Debug.SessionID != task.ChildSessionID {
					continue
				}
				var text strings.Builder
				for _, message := range request.Messages {
					text.WriteString(message.Content + "\n")
				}
				for _, rule := range []string{"Rule of the nested folder", "Rule named by a full path", "Rule of the second folder", "Rule named by a variable"} {
					if !strings.Contains(text.String(), rule) {
						t.Errorf("the first request lacks %q", rule)
					}
				}
				return
			}
			t.Fatalf("no request reached the model: %+v", task.Failure)
		})
	}

	// The records name the worker's own folders as such, and a project folder by its identity.
	f.t = t
	listed := f.coordinatorCalls(commandCall(uuid.NewString(), "sqlite3 \"$db/records.db\" <<'SQL'\n"+
		"SELECT DISTINCT 'at', COALESCE(root_id, 'none'), path FROM worker_paths WHERE path IN ('$scratch/result.md', '@output', 'named/new.go');\nSQL"))
	for _, want := range []string{"at|none|$scratch/result.md", "at|none|@output", "at|library|named/new.go"} {
		if !strings.Contains(listed, want) {
			t.Errorf("worker_paths lacks %s: %s", want, listed)
		}
	}
}
