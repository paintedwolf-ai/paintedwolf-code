package workers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// everyKindWorkflow gets the kinds of worker that its chat may start.
const everyKindWorkflow = `id: every-kind
version: 1.0.0
trigger: /every-kind
request:
  question: What should the workers look at?
initial_posture: build
agents:
  - { id: coordinator, tools: all }
%sphases:
  - id: work
    activity_label: Looking
    complete_when: gates_satisfied
    gates: [evidence_passed:verify]
    next: done
  - id: done
    activity_label: Complete
    terminal: true
    complete_when: orchestration_complete
controls:
  phase_advance: host
`

// Whatever a start accepts in `files` and in its scope, the worker's first
// request reaches the model, with the instructions of the project folders named.
func TestEveryAcceptedAddressGetsAWorkerToItsFirstRequest(t *testing.T) {
	state := t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
	var h *wiring.Harness
	scripts := wiring.NewQueuedWorkerScripts()
	model := llmtest.NewRecordingClient(scripts.Mock(&h))
	h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(model), wiring.WithoutCoordinatorLoop())
	var kinds []string
	var roster strings.Builder
	for _, profile := range h.AgentRegistry.List() {
		if profile.ID != prompts.CoordinatorProfileID {
			kinds = append(kinds, profile.ID)
			fmt.Fprintf(&roster, "  - { id: %s, tools: profile }\n", profile.ID)
		}
	}
	f := workerFlowOn(t, h, "first-turn", func(dir string) {
		folder := filepath.Join(dir, settingsoverlay.DirName(), "workflows", "every-kind")
		testutil.FailErr(t, "create workflow folder", os.MkdirAll(folder, 0o700))
		testutil.FailErr(t, "write workflow", os.WriteFile(filepath.Join(folder, "workflow.yaml"), fmt.Appendf(nil, everyKindWorkflow, roster.String()), 0o600))
	})
	f.scripts = scripts
	h.Sessions.Manager.Catalog.InvalidateEffectiveCatalog(f.sess.ProjectID)
	_, err := h.Workflows.Manager.Starts.StartHuman(f.ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "every-kind", WorkflowVersion: "1.0.0", Request: "Look",
	})
	testutil.FailErr(t, "start workflow", err)
	h.SeedProgress(t, f.ctx, f.sess.ID)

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
	existingNamed := []string{
		".", "main.go", "nested/AGENTS.md",
		filepath.Join(f.dir, "written", "AGENTS.md"),
		"@library/deep/AGENTS.md", "$root_library/named/AGENTS.md",
		filepath.Join(outside, "notes.md"),
	}
	named := []string{
		".", "main.go", "absent/new.go", "nested/*.go", "**/*.go", "main.go/part", "leads-out/notes.md", "../beside.go",
		filepath.Join(f.dir, "written", "new.go"), filepath.Join(f.dir, "written", "*.go"),
		"@library/deep/new.go", "$root_library/named/new.go", filepath.Join(library, "deep", "*.go"),
		filepath.Join(outside, "notes.md"), filepath.Join(outside, "*.md"), "/", "@nowhere/file.go", "$nowhere/file.go",
		strings.Repeat("the notes on the design and ", 8),
	}
	produced := []string{"$scratch/result.md", "${scratch}", "@scratch/*.md", "$output/result.md", "@output"}

	for _, agent := range kinds {
		t.Run(agent, func(t *testing.T) {
			f.t = t
			mode := "read"
			agentNamed := existingNamed
			if writes, _ := prompts.AgentMutationCapable(agent); writes {
				mode = "write"
				agentNamed = named
			}
			canOpen, known := prompts.AgentCanOpenFiles(agent)
			passesFiles := !known || canOpen
			encoded := func(value any) string {
				raw, err := json.Marshal(value)
				testutil.FailErr(t, "encode", err)
				return strings.ReplaceAll(string(raw), "'", "''")
			}
			brief := encoded(map[string]any{"goal": "Look", "done_when": []string{"Looked"}, "context_refs": handed})
			const most = 12 // entries of one list
			files := slices.Collect(slices.Chunk(slices.Concat(handed, agentNamed), most))
			scopes := slices.Collect(slices.Chunk(slices.Concat(agentNamed, produced), most))
			count := len(scopes)
			if passesFiles {
				count = max(len(files), len(scopes))
			}
			var rows, names []string
			for i := range count {
				name := fmt.Sprintf("%s-%d", agent, i)
				names = append(names, name)
				if passesFiles {
					rows = append(rows, fmt.Sprintf("('%s', '%s', '%s', '%s', '%s')", name, agent, brief,
						encoded(map[string]any{"mode": mode, "paths": scopes[i%len(scopes)]}), encoded(files[i%len(files)])))
				} else {
					rows = append(rows, fmt.Sprintf("('%s', '%s', '%s', '%s')", name, agent, brief,
						encoded(map[string]any{"mode": mode, "paths": scopes[i%len(scopes)]})))
				}
			}
			columns := "name, agent_type, brief, scope"
			if passesFiles {
				columns += ", files"
			}
			result := f.coordinatorCalls(commandCall(uuid.NewString(), "sqlite3 \"$db/records.db\" <<'SQL'\n"+
				"INSERT INTO workers("+columns+") VALUES "+strings.Join(rows, ", ")+";\nSQL"))
			jobs := make([]string, len(names))
			for i, name := range names {
				testutil.FailErr(t, "the start was refused: "+result, h.DB.QueryRowContext(f.ctx,
					`SELECT r.job_id FROM worker_rounds r JOIN workers w ON w.id = r.worker_id WHERE w.name = ?`, name).Scan(&jobs[i]))
			}
			f.drain()
			var text strings.Builder
			for i, job := range jobs {
				task, _ := h.Workers.Tasks.Get(job)
				if task == nil || task.ChildSessionID == "" {
					t.Fatalf("%s has no chat: %+v", names[i], task)
				}
				asked := false
				for _, request := range model.AllRequests() {
					if request.Debug.SessionID != task.ChildSessionID {
						continue
					}
					asked = true
					for _, message := range request.Messages {
						text.WriteString(message.Content + "\n")
					}
				}
				if !asked {
					t.Errorf("no request of %s reached the model: %+v", names[i], task.Failure)
				}
			}
			if passesFiles {
				for _, rule := range []string{"Rule of the nested folder", "Rule named by a full path", "Rule of the second folder", "Rule named by a variable"} {
					if !strings.Contains(text.String(), rule) {
						t.Errorf("the requests lack %q", rule)
					}
				}
			}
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
