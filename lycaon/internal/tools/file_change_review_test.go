package tools

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"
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

func TestContentChangePreservesOmittedBeforeMetadata(t *testing.T) {
	tc := ToolContext{}
	largeSize := int64(sourceblob.MaxRevisionContentBytes) + 4096
	const shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	changeA := ContentChange(tc, "/project/big.bin", FileBefore{
		Exists: true,
		Bytes:  nil,
		Size:   largeSize,
		SHA256: shaA,
	}, []byte("replacement\n"))
	if changeA.Preview.Operation != string(api.SourceChangeOpWrite) {
		t.Fatalf("operation = %q, want write", changeA.Preview.Operation)
	}
	if changeA.Preview.BeforeBytes != largeSize {
		t.Fatalf("BeforeBytes = %d, want %d", changeA.Preview.BeforeBytes, largeSize)
	}
	if changeA.Preview.BeforeSHA256 != shaA {
		t.Fatalf("BeforeSHA256 = %q, want %q", changeA.Preview.BeforeSHA256, shaA)
	}
	if changeA.Preview.Before != "" {
		t.Fatalf("Before = %q, want empty", changeA.Preview.Before)
	}
	if !strings.Contains(changeA.Preview.PreviewNote, "too large") {
		t.Fatalf("PreviewNote = %q, want too-large note", changeA.Preview.PreviewNote)
	}

	omitted := ContentChange(tc, "/project/mid.txt", FileBefore{
		Exists: true,
		Bytes:  nil,
		Size:   128,
		SHA256: shaB,
	}, []byte("replacement\n"))
	if omitted.Preview.BeforeBytes != 128 || omitted.Preview.BeforeSHA256 != shaB {
		t.Fatalf("omitted metadata = (%d, %q), want (128, %q)", omitted.Preview.BeforeBytes, omitted.Preview.BeforeSHA256, shaB)
	}
	if omitted.Preview.PreviewNote != PreviewOmitted {
		t.Fatalf("omitted PreviewNote = %q, want %q", omitted.Preview.PreviewNote, PreviewOmitted)
	}
}
