package native

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRestoreVersionEnforcesConversationalReadBasisAndPreservesPositivePath(t *testing.T) {
	dir := t.TempDir()
	v1Content := "package main\n\nfunc main() {}\n"
	v2Content := "package main\n\nfunc broken() {}\n"
	nativefixture.WriteFile(t, dir, "main.go", v2Content)

	ledger := &nativefixture.SourceLedger{
		Heads: map[string]sourceledger.BranchHead{
			"r1/main.go": {FileID: "f1", VersionID: "v2", State: "content"},
		},
		Versions: map[string]sourceledger.RestorableVersion{
			"v1": {ID: "v1", FileID: "f1", ProjectID: "p1", RootID: "r1", Path: "main.go", State: "content", Content: []byte(v1Content)},
			"v2": {ID: "v2", FileID: "f1", ProjectID: "p1", RootID: "r1", Path: "main.go", State: "content", Content: []byte(v2Content)},
		},
	}

	docs := &fakeEditorDocuments{
		docs: map[string]*tools.EditorDocumentText{
			"r1/main.go": {ID: "doc-main", Path: "main.go", Revision: 1, Text: v2Content, IsItsFile: true},
		},
	}
	tool := &RestoreVersionTool{Boundary: nativefixture.Boundary(t)}
	tctx := nativefixture.LedgerContext(dir, ledger)
	tctx.Identity.ProjectID = "p1"
	tctx.Identity.SessionID = "chat-restore"
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
	tctx.Source.EditorDocuments = docs

	// 1. Without a qualifying read, restore_version MUST refuse with EDITOR_DOCUMENT_READ_REQUIRED
	// and leave disk untouched.
	v2SHA := sha256.Sum256([]byte(v2Content))
	_, err := tool.Run(context.Background(), map[string]any{
		"path":       "main.go",
		"version_id": "v1",
	}, tctx)
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.EditorDocumentReadRequired {
		t.Fatalf("restore_version without read = %v, want EDITOR_DOCUMENT_READ_REQUIRED", err)
	}
	diskBytes, readErr := os.ReadFile(filepath.Join(dir, "main.go"))
	testutil.FailErr(t, "read disk after refusal", readErr)
	if got := sha256.Sum256(diskBytes); got != v2SHA {
		t.Fatalf("refused restore_version mutated disk: got=%x want=%x", got, v2SHA)
	}

	doc, ok, openErr := docs.OpenDocument(context.Background(), "p1", sourcebranch.Trunk, "r1", "main.go")
	testutil.FailErr(t, "open doc", openErr)
	if !ok {
		t.Fatal("expected document")
	}

	// 2. Full read authorizes restore_version and restores exact v1 bytes.
	docs.RememberAgentRead("p1", "chat-restore", doc)
	out, err := tool.Run(context.Background(), map[string]any{
		"path":       "main.go",
		"version_id": "v1",
	}, tctx)
	testutil.FailErr(t, "restore_version positive path", err)
	if !strings.Contains(out, "Restored main.go to version v1") {
		t.Fatalf("unexpected receipt: %s", out)
	}
	if len(docs.applied) != 1 {
		t.Fatalf("expected 1 applied edit, got %+v", docs.applied)
	}
	if docs.docs["r1/main.go"].Text != v1Content {
		t.Fatalf("open document text = %q, want %q", docs.docs["r1/main.go"].Text, v1Content)
	}
}

// A restore replaces the whole file, so text that arrived after the chat's read
// is neither overwritten nor reported as restored.
func TestRestoreVersionNeedsAReadOfTheTextItReplaces(t *testing.T) {
	const old, current, unread = "old\n", "new\n", "typed meanwhile\n"
	for _, tc := range []struct {
		name         string
		read         string
		duringReview bool
		wantRefused  bool
	}{
		{name: "older text was read", read: old, wantRefused: true},
		{name: "text arrives during the review", read: current, duringReview: true, wantRefused: true},
		{name: "current text was read", read: current},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			nativefixture.WriteFile(t, dir, "a.txt", current)
			ledger := &nativefixture.SourceLedger{
				Heads:    map[string]sourceledger.BranchHead{"r1/a.txt": {FileID: "f1", VersionID: "v2", State: "content"}},
				Versions: map[string]sourceledger.RestorableVersion{"v1": {ID: "v1", FileID: "f1", ProjectID: "p1", RootID: "r1", Path: "a.txt", State: "content", Content: []byte(old)}},
			}
			document := &tools.EditorDocumentText{ID: "doc", Path: "a.txt", Revision: 2, Text: current, IsItsFile: true}
			docs := &fakeEditorDocuments{docs: map[string]*tools.EditorDocumentText{"r1/a.txt": document}}
			tctx := nativefixture.LedgerContext(dir, ledger)
			tctx.Identity.ProjectID, tctx.Identity.SessionID = "p1", "chat"
			tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindProject
			tctx.Source.EditorDocuments = docs
			docs.RememberAgentRead("p1", "chat", tools.EditorDocumentText{ID: "doc", Path: "a.txt", Revision: 1, Text: tc.read, IsItsFile: true})

			want := old
			if tc.wantRefused {
				want = current
			}
			review := &reviewingGate{}
			if tc.duringReview {
				want = unread
				review.during = func() { document.Revision, document.Text = 3, unread }
			}
			_, err := (&RestoreVersionTool{Boundary: nativefixture.Boundary(t), ContentApply: review}).Run(t.Context(), map[string]any{"path": "a.txt", "version_id": "v1"}, tctx)
			reject := toolrejection.AsToolReject(err)
			if refused := reject != nil && reject.Code == policycode.EditorDocumentReadRequired; refused != tc.wantRefused || !refused && err != nil {
				t.Fatalf("restore answered %v, want refused %t", err, tc.wantRefused)
			}
			if docs.docs["r1/a.txt"].Text != want {
				t.Fatalf("the document holds %q, want %q", docs.docs["r1/a.txt"].Text, want)
			}
		})
	}
}

// reviewingGate approves every change; during runs while the person decides.
type reviewingGate struct {
	ContentReview
	during func()
}

func (g *reviewingGate) PrepareReview(context.Context, string, projectpaths.Resolved, tools.ToolContext) (ContentReview, error) {
	return g, nil
}

func (g *reviewingGate) ApproveText(_ context.Context, _ *string, after string, _ tools.ToolContext) (string, error) {
	if g.during != nil {
		g.during()
	}
	return after, nil
}
