package tools

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestContentApprovalCoversOnlyExactBytesOnce(t *testing.T) {
	tc := ToolContext{
		Files: InvocationFiles{contentReviews: &contentReviews{}},
	}
	tc.RecordContentApproval("/project/AGENTS.md", "old", "proposed", "approved")
	change := FileChange{Path: "/project/AGENTS.md", Preview: api.ApprovalFileChange{Operation: "write", Before: "old", After: "different"}}
	if tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("review authorized different bytes")
	}
	change.Preview.After = "proposed"
	if tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("review authorized the proposal rather than the approved bytes")
	}
	change.Preview.After = "approved"
	change.Path = "/project/nested/AGENTS.md"
	if tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("review authorized another path")
	}
	change.Path = "/project/AGENTS.md"
	if !tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("exact review was not accepted")
	}
	if tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("review was reusable")
	}
}

// A retry of the same proposal inside one invocation reuses the person's
// decision and re-arms the gate for the approved bytes.
func TestContentDecisionCoversARetriedProposal(t *testing.T) {
	tc := ToolContext{
		Files: InvocationFiles{contentReviews: &contentReviews{}},
	}
	if _, ok := tc.ContentDecision("/project/AGENTS.md", "old", "proposed"); ok {
		t.Fatal("no decision exists yet")
	}
	tc.RecordContentApproval("/project/AGENTS.md", "old", "proposed", "approved")
	change := FileChange{Path: "/project/AGENTS.md", Preview: api.ApprovalFileChange{Operation: "write", Before: "old", After: "approved"}}
	if !tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("first landing was not covered")
	}
	final, ok := tc.ContentDecision("/project/AGENTS.md", "old", "proposed")
	if !ok || final != "approved" {
		t.Fatalf("retried decision = %q, %v", final, ok)
	}
	if !tc.Files.contentReviews.consume([]FileChange{change}) {
		t.Fatal("retried landing was not covered again")
	}
	if _, ok := tc.ContentDecision("/project/AGENTS.md", "old", "other"); ok {
		t.Fatal("a different proposal must review again")
	}
}

func TestFileChangeSaysWhatItDoesToContent(t *testing.T) {
	old := "old"
	metadata := ProposedText("a", &old, old)
	metadata.Preview.PreviewNote = "Set file mode"
	moved := ProposedText("a", nil, "new")
	moved.FromPath = "b"
	movedOver := ProposedText("a", &old, "new")
	movedOver.FromPath = "b"
	unshown := ProposedText("a", &old, "new")
	unshown.Preview.PreviewNote = "Large file"
	staged := ProposedText("a", &old, "new")
	staged.Preview.Target = FileChangeTargetIndex
	removed := ProposedText("a", &old, "")
	removed.Preview.AfterSHA256 = ""
	for name, tc := range map[string]struct {
		change            FileChange
		content, existing bool
	}{
		"create":               {ProposedText("a", nil, ""), true, false},
		"write":                {ProposedText("a", &old, "new"), true, true},
		"empty":                {ProposedText("a", &old, ""), true, true},
		"cannot be shown":      {unshown, true, true},
		"move":                 {moved, true, false},
		"move onto a file":     {movedOver, true, true},
		"metadata":             {metadata, false, false},
		"removal":              {removed, false, false},
		"staging for a commit": {staged, false, false},
	} {
		if tc.change.ChangesContent() != tc.content || tc.change.EditsExisting() != tc.existing {
			t.Errorf("%s: changes content %v, edits existing %v; want %v, %v", name, tc.change.ChangesContent(), tc.change.EditsExisting(), tc.content, tc.existing)
		}
	}
}
