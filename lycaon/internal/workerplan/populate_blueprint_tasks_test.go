package workerplan_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/plantasks"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPopulateBlueprintTasksSharedCases(t *testing.T) {
	testBlueprintTaskFieldNames(t)
	testBlueprintTaskDefaultsAndScope(t)
	testBlueprintTaskBlockParsing(t)
	testBlueprintTaskValidation(t)
}

func testBlueprintTaskFieldNames(t *testing.T) {
	t.Run("other case in field names", func(t *testing.T) {
		bp := &api.Blueprint{
			Title: "Case plan",
			Content: "# Case plan\n\n<!-- lycaon:tasks " +
				`[{"ID":"t1","Title":"Mixed case","Files":["pkg/a.go"],"Verify":["go test ./pkg/..."]}]` +
				" -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.ContentDigest != blueprint.ContentDigest(bp.Content) {
			t.Fatalf("content_digest = %q, want %q", bp.ContentDigest, blueprint.ContentDigest(bp.Content))
		}
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || bp.Tasks[0].Default {
			t.Fatalf("tasks = %+v, want 1 explicit task", bp.Tasks)
		}
		if got := bp.Tasks[0].Files; len(got) != 1 || got[0] != "pkg/a.go" {
			t.Fatalf("files = %v, want [pkg/a.go]", got)
		}
		if got := bp.Tasks[0].Verify; len(got) != 1 || got[0] != "go test ./pkg/..." {
			t.Fatalf("verify = %v, want [go test ./pkg/...]", got)
		}
	})

	t.Run("double key files and Files in one object", func(t *testing.T) {
		bp := &api.Blueprint{
			Title: "Double key plan",
			Content: "# Double key\n\n<!-- lycaon:tasks " +
				`[{"id":"t1","title":"Double","files":["a.go"],"Files":["b.go"]}]` +
				" -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || len(bp.Tasks[0].Files) != 1 || bp.Tasks[0].Files[0] != "b.go" {
			t.Fatalf("files = %v, want [b.go] (matching Go json.Unmarshal)", bp.Tasks[0].Files)
		}
	})
}

func testBlueprintTaskDefaultsAndScope(t *testing.T) {
	t.Run("four empty forms produce default task", func(t *testing.T) {
		cases := map[string]string{
			"no_block":    "# Plan\n\n## Goal\n\nShip it.\n",
			"empty_block": "# Plan\n\n<!-- lycaon:tasks -->\n",
			"empty_array": "# Plan\n\n<!-- lycaon:tasks [] -->\n",
			"null_value":  "# Plan\n\n<!-- lycaon:tasks null -->\n",
		}
		for name, content := range cases {
			t.Run(name, func(t *testing.T) {
				bp := &api.Blueprint{Title: "Plan", Content: content}
				workerplan.PopulateBlueprintTasks(bp)
				if bp.TasksError != nil {
					t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
				}
				if len(bp.Tasks) != 1 || !bp.Tasks[0].Default {
					t.Fatalf("tasks = %+v, want 1 default task", bp.Tasks)
				}
				if len(bp.Tasks[0].Files) != 1 || bp.Tasks[0].Files[0] != "**/*" {
					t.Fatalf("default files = %v, want [**/*]", bp.Tasks[0].Files)
				}
			})
		}
	})

	t.Run("task with empty files list is unrestricted", func(t *testing.T) {
		bp := &api.Blueprint{
			Title:   "Unrestricted",
			Content: "# Unrestricted\n\n<!-- lycaon:tasks [{\"id\":\"t1\",\"title\":\"Any file\",\"files\":[]}] -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || len(bp.Tasks[0].Files) != 0 {
			t.Fatalf("tasks = %+v, want 1 task with empty files", bp.Tasks)
		}
		// An empty files list is unrestricted and overlaps every path.
		if !plantasks.PathsOverlap(bp.Tasks[0].Files, []string{"any/file.go"}) {
			t.Fatal("expected empty files list to be unrestricted in PathsOverlap")
		}
	})
}

func testBlueprintTaskBlockParsing(t *testing.T) {
	t.Run("line break and HTML comment opener in title path and verify", func(t *testing.T) {
		rawTask := []map[string]any{{
			"id":     "t1",
			"title":  "Line1\n<!-- keep title",
			"files":  []string{"dir/<!--file.go"},
			"verify": []string{"echo \"<!-- ok\"\nprintf done"},
		}}
		encoded, err := json.Marshal(rawTask)
		if err != nil {
			t.Fatal(err)
		}
		bp := &api.Blueprint{
			Title:   "Special chars",
			Content: "# Special\n\n<!-- lycaon:tasks " + string(encoded) + " -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 {
			t.Fatalf("len(tasks) = %d, want 1", len(bp.Tasks))
		}
		got := bp.Tasks[0]
		if !strings.Contains(got.Title, "\n<!-- keep title") {
			t.Fatalf("title = %q, want newline and <!-- preserved", got.Title)
		}
		if len(got.Files) != 1 || !strings.Contains(got.Files[0], "<!--file.go") {
			t.Fatalf("files = %v, want <!-- preserved", got.Files)
		}
		if len(got.Verify) != 1 || !strings.Contains(got.Verify[0], "<!-- ok") || !strings.Contains(got.Verify[0], "\n") {
			t.Fatalf("verify = %v, want newline and <!-- preserved", got.Verify)
		}
	})

	t.Run("two blocks reads first block", func(t *testing.T) {
		bp := &api.Blueprint{
			Title: "Two blocks",
			Content: "# Two blocks\n\n" +
				`<!-- lycaon:tasks [{"id":"first","title":"First wins","files":["a.go"]}] -->` + "\n\n" +
				`<!-- lycaon:tasks [{"id":"second","title":"Ignored","files":["b.go"]}] -->` + "\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || bp.Tasks[0].ID != "first" {
			t.Fatalf("tasks = %+v, want only first block", bp.Tasks)
		}
	})

	t.Run("block inside code fence is parsed identically to ParseBlueprintLegs", func(t *testing.T) {
		bp := &api.Blueprint{
			Title: "Fenced",
			Content: "# Fenced\n\n```markdown\n" +
				`<!-- lycaon:tasks [{"id":"fenced-1","title":"Inside fence","files":["pkg/f.go"]}] -->` +
				"\n```\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("unexpected tasks_error: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || bp.Tasks[0].ID != "fenced-1" {
			t.Fatalf("tasks = %+v, want fenced-1 matching ParseBlueprintLegs", bp.Tasks)
		}
	})
}

func testBlueprintTaskValidation(t *testing.T) {
	t.Run("refused graph returns tasks_error and omits tasks", func(t *testing.T) {
		bp := &api.Blueprint{
			Title: "Cycle",
			Content: "# Cycle\n\n<!-- lycaon:tasks " +
				`[{"id":"a","title":"A","files":["a.go"],"depends_on":["b"]},{"id":"b","title":"B","files":["b.go"],"depends_on":["a"]}]` +
				" -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if len(bp.Tasks) != 0 {
			t.Fatalf("tasks = %+v, want empty on refusal", bp.Tasks)
		}
		if bp.TasksError == nil || bp.TasksError.Reason != "dependency_cycle" || bp.TasksError.Message == "" {
			t.Fatalf("tasks_error = %+v, want dependency_cycle with message", bp.TasksError)
		}
	})

	t.Run("unknown field in tasks block is refused before approval and names the field", func(t *testing.T) {
		bp := &api.Blueprint{
			Title:  "Unknown field",
			Status: api.BlueprintStatusDraft,
			Content: "# Unknown field\n\n<!-- lycaon:tasks " +
				`[{"id":"t1","title":"Run","files":["a.go"],"hidden_note":"secret"}]` +
				" -->\n",
		}
		workerplan.PopulateBlueprintTasks(bp)
		if len(bp.Tasks) != 0 {
			t.Fatalf("tasks = %+v, want empty on unknown field refusal", bp.Tasks)
		}
		if bp.TasksError == nil || bp.TasksError.Reason != "tasks_unknown_field" {
			t.Fatalf("tasks_error = %+v, want tasks_unknown_field", bp.TasksError)
		}
		if !strings.Contains(bp.TasksError.Message, `"hidden_note"`) {
			t.Fatalf("tasks_error.message = %q, want field name \"hidden_note\"", bp.TasksError.Message)
		}
	})

	t.Run("already-approved plan with unknown field is not stopped", func(t *testing.T) {
		bp := &api.Blueprint{
			Title:  "Legacy approved",
			Status: api.BlueprintStatusApproved,
			Content: "# Legacy approved\n\n<!-- lycaon:tasks " +
				`[{"id":"t1","title":"Run","files":["a.go"],"legacy_extra":"ok"}]` +
				" -->\n",
		}
		legs, err := workerplan.ParseBlueprintLegsApproved(bp)
		if err != nil {
			t.Fatalf("ParseBlueprintLegsApproved returned error for already-approved plan: %v", err)
		}
		if len(legs) != 1 || legs[0].WorkID != "t1" {
			t.Fatalf("legs = %+v, want 1 leg t1", legs)
		}
		workerplan.PopulateBlueprintTasks(bp)
		if bp.TasksError != nil {
			t.Fatalf("PopulateBlueprintTasks unexpected error on approved plan: %+v", bp.TasksError)
		}
		if len(bp.Tasks) != 1 || bp.Tasks[0].ID != "t1" {
			t.Fatalf("tasks = %+v, want 1 task t1", bp.Tasks)
		}
	})
}

func wireFixtureBlueprints() map[string]*api.Blueprint {
	updatedAt := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	explicit := &api.Blueprint{
		ID:        "bp-explicit",
		ProjectID: "project-1",
		Title:     "Explicit tasks plan",
		Path:      ".paintedwolf/blueprints/explicit.md",
		Content: "# Explicit tasks plan — résumé\n\n## Goal\n\nShip it.\n\n<!-- lycaon:tasks " +
			`[{"id":"t1","title":"Update parser","files":["pkg/a.go"],"verify":["go test ./pkg/..."]},{"id":"t2","title":"Wire UI","files":["ui/b.tsx"],"depends_on":["t1"]}]` +
			" -->\n",
		Status:    api.BlueprintStatusDraft,
		Version:   1,
		UpdatedAt: updatedAt,
	}
	workerplan.PopulateBlueprintTasks(explicit)

	defaultPlan := &api.Blueprint{
		ID:        "bp-default",
		ProjectID: "project-1",
		Title:     "Default plan",
		Path:      ".paintedwolf/blueprints/default.md",
		Content:   "# Default plan\n\n## Goal\n\nNo task block.\n",
		Status:    api.BlueprintStatusDraft,
		Version:   1,
		UpdatedAt: updatedAt,
	}
	workerplan.PopulateBlueprintTasks(defaultPlan)

	refused := &api.Blueprint{
		ID:        "bp-refused",
		ProjectID: "project-1",
		Title:     "Refused plan",
		Path:      ".paintedwolf/blueprints/refused.md",
		Content: "# Refused plan\n\n## Goal\n\nCycle.\n\n<!-- lycaon:tasks " +
			`[{"id":"a","title":"A","files":["a.go"],"depends_on":["b"]},{"id":"b","title":"B","files":["b.go"],"depends_on":["a"]}]` +
			" -->\n",
		Status:    api.BlueprintStatusDraft,
		Version:   1,
		UpdatedAt: updatedAt,
	}
	workerplan.PopulateBlueprintTasks(refused)

	return map[string]*api.Blueprint{
		"explicit": explicit,
		"default":  defaultPlan,
		"refused":  refused,
	}
}

func TestPopulateBlueprintTasksEncodedJSON(t *testing.T) {
	fixtures := wireFixtureBlueprints()

	t.Run("valid plan omits tasks_error key and strips server-read block from display_content", func(t *testing.T) {
		rawBytes, err := json.Marshal(fixtures["explicit"])
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(rawBytes, &obj); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if _, exists := obj["tasks_error"]; exists {
			t.Fatalf("valid plan JSON unexpectedly contains tasks_error: %s", string(rawBytes))
		}
		if _, exists := obj["tasks"]; !exists {
			t.Fatalf("valid plan JSON missing tasks: %s", string(rawBytes))
		}
		display, ok := obj["display_content"].(string)
		if !ok {
			t.Fatalf("valid plan JSON missing display_content: %s", string(rawBytes))
		}
		if strings.Contains(display, "<!-- lycaon:tasks") {
			t.Fatalf("display_content still contains tasks block: %q", display)
		}
		if !strings.Contains(display, "résumé") || !strings.Contains(display, "Ship it.") {
			t.Fatalf("display_content lost non-ASCII/body text: %q", display)
		}
	})

	t.Run("refused plan encodes tasks_error and omits tasks", func(t *testing.T) {
		rawBytes, err := json.Marshal(fixtures["refused"])
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var obj map[string]any
		if err := json.Unmarshal(rawBytes, &obj); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if _, exists := obj["tasks"]; exists {
			t.Fatalf("refused plan JSON unexpectedly contains tasks: %s", string(rawBytes))
		}
		tasksErr, ok := obj["tasks_error"].(map[string]any)
		if !ok || tasksErr["reason"] != "dependency_cycle" {
			t.Fatalf("refused plan tasks_error = %#v, want dependency_cycle", obj["tasks_error"])
		}
	})

	t.Run("matches Den wire fixture byte-for-byte", func(t *testing.T) {
		encoded, err := json.MarshalIndent(fixtures, "", "  ")
		if err != nil {
			t.Fatalf("json.MarshalIndent: %v", err)
		}
		encoded = append(encoded, '\n')
		fixturePath := filepath.Join("..", "..", "..", "lycaon-den", "src", "components", "blueprint", "__fixtures__", "server-encoded-blueprints.json")
		got, err := os.ReadFile(fixturePath)
		if err != nil {
			t.Fatalf("read fixture %s: %v", fixturePath, err)
		}
		if string(got) != string(encoded) {
			t.Fatalf("Den wire fixture %s drifted from Go json.Marshal output.\nwant:\n%s\ngot:\n%s", fixturePath, string(encoded), string(got))
		}
	})
}

func TestPlantasksDefaultConstantsMatchHostConstants(t *testing.T) {
	legs, err := workerplan.ParseBlueprintLegs(&api.Blueprint{
		Title:   "Default constants",
		Content: "# Default constants\n",
	})
	if err != nil {
		t.Fatalf("ParseBlueprintLegs: %v", err)
	}
	if len(legs) != 1 {
		t.Fatalf("len(legs) = %d, want 1", len(legs))
	}
	if legs[0].AgentType != orchestration.ProfileImplementer {
		t.Fatalf("default AgentType = %q, want %q", legs[0].AgentType, orchestration.ProfileImplementer)
	}
	if legs[0].ScopeMode != workerrecords.ScopeWrite {
		t.Fatalf("default ScopeMode = %q, want %q", legs[0].ScopeMode, workerrecords.ScopeWrite)
	}
}
