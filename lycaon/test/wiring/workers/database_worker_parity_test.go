package workers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type persistedToolReceipt struct {
	Tool    string `json:"tool"`
	Outcome string `json:"outcome"`
	Content string `json:"content"`
	Command struct {
		State      string `json:"state"`
		StatusCode int    `json:"status_code"`
		SettledAt  string `json:"settled_at"`
	} `json:"command_program"`
}

type commandDeliveryReceipt struct {
	State     string `json:"state"`
	Status    int    `json:"status"`
	Stdout    string `json:"stdout"`
	Truncated bool   `json:"truncated"`
}

type durableJourneyOutcome struct {
	Files         map[string]string
	Investigation string
	Receipt       commandDeliveryReceipt
}

func snapshotWorkspaceFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	testutil.FailErr(t, "walk workspace", filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == ".paintedwolf" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		files[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:]) + ":" + string(raw)
		return nil
	}))
	return files
}

func readPersistedCommandReceipt(t *testing.T, f *workerFlow, callID string) commandDeliveryReceipt {
	t.Helper()
	var raw string
	testutil.FailErr(t, "query persisted tool receipt", f.h.DB.QueryRowContext(
		f.ctx,
		`SELECT tool_result_json FROM messages WHERE session_id = ? AND tool_result_call_id = ? ORDER BY ord DESC LIMIT 1`,
		f.sess.ID, callID,
	).Scan(&raw))
	var persisted persistedToolReceipt
	testutil.FailErr(t, "decode persisted tool receipt", json.Unmarshal([]byte(raw), &persisted))
	if persisted.Tool != "command" || persisted.Outcome != "completed" ||
		persisted.Command.State != "completed" || persisted.Command.StatusCode != 0 || persisted.Command.SettledAt == "" {
		t.Fatalf("unexpected persisted command receipt: %+v", persisted)
	}
	idx := strings.Index(persisted.Content, "{")
	if idx < 0 {
		t.Fatalf("persisted command content missing JSON delivery body: %q", persisted.Content)
	}
	var delivery commandDeliveryReceipt
	dec := json.NewDecoder(strings.NewReader(persisted.Content[idx:]))
	testutil.FailErr(t, "decode command delivery body", dec.Decode(&delivery))
	if delivery.State != "completed" || delivery.Status != 0 || delivery.Truncated {
		t.Fatalf("unexpected command delivery body: %+v", delivery)
	}
	return delivery
}

// investigationCalls uses a pattern that leaves out records.db, which every
// session has.
func investigationCalls() (api.ToolCall, api.ToolCall) {
	saveSQL := `sqlite3 "$db"/[!r]*.db "CREATE TABLE review_queue(name TEXT PRIMARY KEY, note TEXT NOT NULL); ` +
		`INSERT INTO review_queue SELECT name, 'check-'||lower(name) FROM definitions WHERE kind='function'; ` +
		`CREATE VIEW queue_view AS SELECT d.name AS name, q.name IS NOT NULL AS queued FROM definitions d ` +
		`LEFT JOIN review_queue q ON q.name=d.name WHERE d.kind='function'; ` +
		`SELECT 'queued='||count(*) FROM review_queue;"`
	readSQL := `sqlite3 -readonly "$db"/[!r]*.db "` +
		`SELECT 'queue='||group_concat(item, ',') FROM (` +
		`SELECT q.name||':'||q.note||':'||EXISTS(SELECT 1 FROM definitions d WHERE d.kind='function' AND d.name=q.name) AS item ` +
		`FROM review_queue q ORDER BY q.name); ` +
		`SELECT 'view='||group_concat(name||':'||queued, ',') FROM (SELECT name, queued FROM queue_view ORDER BY name)"`
	return api.ToolCall{ID: "save-investigation", Name: "command", Args: map[string]any{"command": saveSQL}},
		api.ToolCall{ID: "read-investigation", Name: "command", Args: map[string]any{"command": readSQL}}
}

// TestSingleSessionAndStackedWorkersReachIdenticalDurableOutcomes proves that
// running a two-step code edit and saved session-database investigation in one
// session produces the exact same durable workspace files, saved investigation
// rows, and command receipts as splitting the work across an isolated lower
// worker and a stacked worker over it, then publishing the stacked overlay.
func TestSingleSessionAndStackedWorkersReachIdenticalDurableOutcomes(t *testing.T) {
	const (
		seedOrigin  = "package example\nfunc Before() {}\n"
		seedCaller  = "package example\nfunc Call() { Before() }\n"
		afterOrigin = "package example\nfunc Before() {}\nfunc Helper() {}\n"
		afterCaller = "package example\nfunc Call() { Before(); Helper() }\n"
	)

	// 1. Single-session baseline through the real coordinator turn loop.
	singleFlow := newWorkerFlow(t, "parity-single")
	singleFlow.seed("origin.go", seedOrigin)
	singleFlow.seed("caller.go", seedCaller)
	wiring.AttachDefaultAmbient(t, singleFlow.h, singleFlow.ctx, singleFlow.sess.ID)
	saveCall, readCall := investigationCalls()
	singleFlow.scripts.SetCoordinatorReply("Applied edits and verified saved investigation. [command#1]\n[verify: inspection - database parity verified]")
	singleFlow.scripts.Push("coordinator",
		writes("origin.go", afterOrigin),
		writes("caller.go", afterCaller),
		saveCall,
		readCall,
		api.ToolCall{ID: "progress-single", Name: "update_progress", Args: singleFlow.h.ProgressUpdateArgs(t, singleFlow.ctx, singleFlow.sess.ID, "## Progress\n- [x] single-session edits and investigation\n")},
	)
	_, err := singleFlow.h.Sessions.Manager.Submissions.Prompt(singleFlow.ctx, singleFlow.sess.ID, "Add Helper, update Call, and save the review queue investigation.")
	testutil.FailErr(t, "single-session coordinator turn", err)
	if n := singleFlow.workerCount(); n != 0 {
		t.Fatalf("single-session baseline spawned %d workers", n)
	}
	singleReceipt := readPersistedCommandReceipt(t, singleFlow, readCall.ID)
	single := durableJourneyOutcome{
		Files:         snapshotWorkspaceFiles(t, singleFlow.dir),
		Investigation: singleReceipt.Stdout,
		Receipt:       singleReceipt,
	}

	// 2. Isolated lower worker + stacked upper worker over it.
	stackedFlow := newWorkerFlow(t, "parity-stacked")
	stackedFlow.seed("origin.go", seedOrigin)
	stackedFlow.seed("caller.go", seedCaller)

	stackedFlow.scripts.Push("implementer", writes("origin.go", afterOrigin), delivers("complete", "Added Helper to origin.go."))
	stackedFlow.start("lower", "implementer", "Add Helper to origin.go.", "origin.go")
	stackedFlow.drain()
	stackedFlow.wantState("lower", workerstate.Delivered, workerstate.ReasonUnaccounted)
	r1 := stackedFlow.result("lower", 1)
	if r1.CheckpointID == "" {
		t.Fatalf("lower worker produced no checkpoint: %+v", r1)
	}
	// Primary workspace stays isolated before publication.
	stackedFlow.wantPrimary("origin.go", seedOrigin)
	stackedFlow.wantPrimary("caller.go", seedCaller)

	// Spawn a stacked worker over lower's unlanded overlay.
	stackedArgs := wiring.TaskToolArgs("implementer", "Update caller.go to call Helper.", "caller.go")
	stackedArgs["name"] = "upper"
	stackedArgs["scope"].(map[string]any)["base_overlay_id"] = r1.ResultID
	stackedFlow.scripts.Push("implementer", reads("origin.go"), writes("caller.go", afterCaller), delivers("complete", "Updated caller.go to call Helper."))
	stackedFlow.run("task", stackedArgs)
	stackedFlow.drain()
	stackedFlow.wantState("upper", workerstate.Delivered, workerstate.ReasonUnaccounted)
	r2 := stackedFlow.result("upper", 1)
	if r2.CheckpointID == "" {
		t.Fatalf("stacked upper worker produced no checkpoint: %+v", r2)
	}
	stackedFlow.wantPrimary("origin.go", seedOrigin)
	stackedFlow.wantPrimary("caller.go", seedCaller)

	// Publish the stacked overlay, landing both lower and upper changes.
	stackedFlow.run("promote_overlay", map[string]any{"overlay_id": r2.ResultID})
	stackedFlow.wantChange("upper", r2.ResultID, workerrecords.ChangeLanded)

	// Run the exact same saved investigation and read-only receipt check after publication.
	wiring.AttachDefaultAmbient(t, stackedFlow.h, stackedFlow.ctx, stackedFlow.sess.ID)
	stackedSave, stackedRead := investigationCalls()
	stackedFlow.scripts.SetCoordinatorReply("Verified saved investigation after stacked worker publication. [command#1]\n[verify: inspection - database parity verified]")
	stackedFlow.scripts.Push("coordinator",
		stackedSave,
		stackedRead,
		api.ToolCall{ID: "progress-stacked", Name: "update_progress", Args: stackedFlow.h.ProgressUpdateArgs(t, stackedFlow.ctx, stackedFlow.sess.ID, "## Progress\n- [x] stacked-worker publication and investigation\n")},
	)
	_, err = stackedFlow.h.Sessions.Manager.Submissions.Prompt(stackedFlow.ctx, stackedFlow.sess.ID, "Save and verify the review queue investigation after publication.")
	testutil.FailErr(t, "stacked-worker investigation turn", err)
	stackedReceipt := readPersistedCommandReceipt(t, stackedFlow, stackedRead.ID)
	stacked := durableJourneyOutcome{
		Files:         snapshotWorkspaceFiles(t, stackedFlow.dir),
		Investigation: stackedReceipt.Stdout,
		Receipt:       stackedReceipt,
	}

	if !maps.Equal(single.Files, stacked.Files) {
		t.Fatalf("workspace trees diverged:\nsingle=%v\nstacked=%v", single.Files, stacked.Files)
	}
	if single.Investigation != stacked.Investigation {
		t.Fatalf("saved investigation diverged:\nsingle=%q\nstacked=%q", single.Investigation, stacked.Investigation)
	}
	if single.Receipt != stacked.Receipt {
		t.Fatalf("command receipt diverged:\nsingle=%+v\nstacked=%+v", single.Receipt, stacked.Receipt)
	}
	if !strings.Contains(stacked.Investigation, "Helper:check-helper:1") {
		t.Fatalf("investigation missing lower worker symbol Helper: %q", stacked.Investigation)
	}
}
