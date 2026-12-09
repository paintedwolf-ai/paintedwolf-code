package toolexecution

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolschema"
)

// Approval path review reads each bundled tool's declared path arguments, and
// treats every string of a tool without a bundled schema as a file.
func TestApprovalFilesFollowSchemaPathArguments(t *testing.T) {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		t.Fatalf("LoadBundled: %v", err)
	}
	for name, entry := range schemas.Tools {
		if toolPathEntry(name) == nil {
			t.Errorf("%s: bundled schema not found for approval review", name)
			continue
		}
		args := map[string]any{"undefined_argument": "undefined"}
		got := toolschema.PathArgumentValues(&entry, args)
		if !slices.Equal(got, []string{"undefined"}) {
			t.Errorf("%s: undefined argument = %q", name, got)
		}
	}
	got := filesFromArgs("tool_without_a_bundled_schema", map[string]any{"query": "text", "nested": []any{"value"}})
	slices.Sort(got)
	if !slices.Equal(got, []string{"text", "value"}) {
		t.Errorf("unknown tool files = %q", got)
	}
}
