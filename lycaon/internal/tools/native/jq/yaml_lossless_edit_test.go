package jq

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// TestYAMLDuplicateKeysRejectedAtEveryLevel verifies that duplicate mapping keys
// at root, nested mapping, and sequence-item levels are refused as JQ_EDIT_LOSSY
// (duplicate_key) before mutation, while distinct keys across levels succeed.
func TestYAMLDuplicateKeysRejectedAtEveryLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "root duplicate key",
			yaml: "a: 1\na: 2\n",
		},
		{
			name: "nested mapping duplicate key",
			yaml: "outer:\n  k: 1\n  k: 2\n",
		},
		{
			name: "sequence item mapping duplicate key",
			yaml: "items:\n  - id: 1\n    id: 2\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := OpenDocument("config.yaml", "yaml", tc.yaml)
			if err == nil || doc != nil {
				t.Fatalf("expected duplicate_key refusal for %q, got doc=%+v err=%v", tc.yaml, doc, err)
			}
			reject := toolrejection.AsToolReject(err)
			if reject == nil || reject.Code != policycode.JqEditLossy || reject.Data["kind"] != "duplicate_key" {
				t.Fatalf("got err=%v (reject=%+v), want JQ_EDIT_LOSSY kind=duplicate_key", err, reject)
			}
		})
	}

	// Negative control: same key name at different levels is valid.
	valid := "k: 1\nnested:\n  k: 2\n"
	doc, err := OpenDocument("config.yaml", "yaml", valid)
	if err != nil || doc == nil {
		t.Fatalf("distinct levels must be accepted, got err=%v", err)
	}
}

// A result continues the document it came from, with that document's marker
// and comments, and a new document has none.
func TestYAMLResultsKeepTheirOwnDocument(t *testing.T) {
	for _, tc := range []struct{ name, text, query, want string }{
		{"leading marker", "---\n# keep comment\nname: old\n", `.name = "new"`, "---\n# keep comment\nname: new\n"},
		{"filtered stream", "# zero\nname: first\n---\n# one\nname: second\n", `select(.name == "second") | .name = "updated"`, "# one\nname: updated\n"},
	} {
		if got := mustEdit(t, "config.yaml", tc.text, tc.query); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
