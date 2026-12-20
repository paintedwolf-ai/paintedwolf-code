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
	"github.com/lycaon/lycaon/test/wiring"
)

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

func decodeCommandReceipt(t *testing.T, raw string) commandDeliveryReceipt {
	t.Helper()
	idx := strings.Index(raw, "{")
	if idx < 0 {
		t.Fatalf("command output missing JSON delivery body: %q", raw)
	}
	var receipt commandDeliveryReceipt
	dec := json.NewDecoder(strings.NewReader(raw[idx:]))
	testutil.FailErr(t, "decode command delivery receipt", dec.Decode(&receipt))
	return receipt
}

func runSavedInvestigationAndReceipt(t *testing.T, f *workerFlow) (string, commandDeliveryReceipt) {
	t.Helper()
	saveSQL := `sqlite3 "$db"/*.db "CREATE TABLE review_queue(name TEXT PRIMARY KEY, note TEXT NOT NULL); ` +
		`INSERT INTO review_queue SELECT name, 'check-'||lower(name) FROM definitions WHERE kind='function'; ` +
		`CREATE VIEW queue_view AS SELECT d.name AS name, q.name IS NOT NULL AS queued FROM definitions d ` +
		`LEFT JOIN review_queue q ON q.name=d.name WHERE d.kind='function'; ` +
		`SELECT 'queued='||count(*) FROM review_queue;"`
	saveRaw := f.run("command", map[string]any{"command": saveSQL})
	saveReceipt := decodeCommandReceipt(t, saveRaw)
	if saveReceipt.State != "completed" || saveReceipt.Status != 0 || saveReceipt.Truncated {
		t.Fatalf("unexpected save investigation receipt: %+v", saveReceipt)
	}

	readSQL := `sqlite3 -readonly "$db"/*.db "` +
		`SELECT 'queue='||group_concat(item, ',') FROM (` +
		`SELECT q.name||':'||q.note||':'||EXISTS(SELECT 1 FROM definitions d WHERE d.kind='function' AND d.name=q.name) AS item ` +
		`FROM review_queue q ORDER BY q.name); ` +
		`SELECT 'view='||group_concat(name||':'||queued, ',') FROM (SELECT name, queued FROM queue_view ORDER BY name)"`
	readRaw := f.run("command", map[string]any{"command": readSQL})
	readReceipt := decodeCommandReceipt(t, readRaw)
	if readReceipt.State != "completed" || readReceipt.Status != 0 || readReceipt.Truncated {
		t.Fatalf("unexpected read investigation receipt: %+v", readReceipt)
	}
	return readReceipt.Stdout, readReceipt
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

	// 1. Single-session baseline.
	singleFlow := newWorkerFlow(t, "parity-single")
	singleFlow.seed("origin.go", seedOrigin)
	singleFlow.seed("caller.go", seedCaller)
	singleFlow.run("command", map[string]any{"command": "printf 'package example\\nfunc Before() {}\\nfunc Helper() {}\\n' > origin.go"})
	singleFlow.run("command", map[string]any{"command": "printf 'package example\\nfunc Call() { Before(); Helper() }\\n' > caller.go"})
	singleInv, singleReceipt := runSavedInvestigationAndReceipt(t, singleFlow)
	single := durableJourneyOutcome{
		Files:         snapshotWorkspaceFiles(t, singleFlow.dir),
		Investigation: singleInv,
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
	stackedFlow.wantChange("lower", r1.ResultID, workerrecords.ChangeLanded)
	stackedFlow.wantChange("upper", r2.ResultID, workerrecords.ChangeLanded)

	stackedInv, stackedReceipt := runSavedInvestigationAndReceipt(t, stackedFlow)
	stacked := durableJourneyOutcome{
		Files:         snapshotWorkspaceFiles(t, stackedFlow.dir),
		Investigation: stackedInv,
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
