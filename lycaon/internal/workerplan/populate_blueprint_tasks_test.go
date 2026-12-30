package workerplan_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPopulateBlueprintTasksSharedCases(t *testing.T) {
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
		// Confirm validate.go treats empty files as overlapping everything (unrestricted).
		if !workerplan.PathsOverlap(bp.Tasks[0].Files, []string{"any/file.go"}) {
			t.Fatal("expected empty files list to be unrestricted in PathsOverlap")
		}
	})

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
}
