package sourcecontracts

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/api/apitest"
)

type promptDocumentReads struct{ db.Handle }
type failPromptDocumentRead struct{}

// Only the editor store sees this handle. Fail its first row read in the
// selected request without canceling project resolution or the prompt.
func (d promptDocumentReads) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if failed, ok := ctx.Value(failPromptDocumentRead{}).(*atomic.Bool); ok && failed.CompareAndSwap(false, true) {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		return d.Handle.QueryRowContext(canceled, query, args...)
	}
	return d.Handle.QueryRowContext(ctx, query, args...)
}

func TestPromptReferenceLinesFollowChatCheckout(t *testing.T) {
	srv, _, projectID := contractfixture.NewWorktreeTestServer(t, func(d *hostapi.Dependencies) {
		ledger := sourceledger.New(d.Core.Database, t.TempDir(), sourceledger.Timing{})
		d.Source.SourceLedger = ledger
		store := editordoc.NewStoreAt(promptDocumentReads{d.Core.Database}, db.DataDir(d.Core.Database))
		docs := editordoc.New(store, ledger, ledger.History, d.Core.Projects, documentcore.New)
		t.Cleanup(func() { _ = docs.Close(context.Background()) })
		d.Source.EditorDocuments = docs
	})
	main := contractfixture.CreateSessionForProject(t, srv, projectID)
	linked, _, binding := contractfixture.CreateBoundSession(t, srv, projectID)
	base := contractfixture.GetSourceWorkspaceView(t, srv, projectID, main.ID)
	bound := contractfixture.GetSourceWorkspaceView(t, srv, projectID, linked.ID)
	if len(base.Roots) != 1 || len(bound.Roots) != 1 || base.Roots[0].ID != bound.Roots[0].ID ||
		base.Roots[0].Path == bound.Roots[0].Path || bound.Roots[0].WorktreeID != binding.WorktreeID {
		t.Fatalf("expected one shared root in distinct checkouts: main=%+v linked=%+v", base.Roots, bound.Roots)
	}

	const path = "README.md"
	rootID := base.Roots[0].ID
	body := func(line string) string { return "excluded-before\n" + line + "\nexcluded-after\n" }
	for dir, line := range map[string]string{base.Roots[0].Path: "main-disk", bound.Roots[0].Path: "linked-disk"} {
		testutil.FailErr(t, "write saved selection", os.WriteFile(filepath.Join(dir, path), []byte(body(line)), 0o600))
	}
	refs := srv.Admin.Prompt.References
	selection := []wire.PromptReferencePart{apitest.NewPromptReferencePathFile(wire.PromptReferencePathFilePart{
		ProjectID: projectID, RootID: rootID, Path: path, StartLine: 2, EndLine: 2,
	})}
	check := func(name string, chat wire.Session, want string) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var failed atomic.Bool
			if want == "" {
				ctx = context.WithValue(ctx, failPromptDocumentRead{}, &failed)
			}
			deps := refs.ReferenceDeps(ctx, &chat)
			if want == "" {
				read := deps.ReadLines
				deps.ReadLines = func(project, root, path string, start, end int) (string, error) {
					lines, err := read(project, root, path, start, end)
					if !errors.Is(err, context.Canceled) || lines != "" {
						t.Errorf("failed document read returned lines %q and error %v", lines, err)
					}
					return lines, err
				}
			}
			result, err := promptattach.IngestReferences(deps, promptattach.NewTurnPreviewBudget(refs.Caps), selection)
			testutil.FailErr(t, "attach selection", err)
			if len(result.Parts) != 1 || result.Parts[0].RootID != rootID || result.Parts[0].Path != path ||
				result.Parts[0].StartLine != 2 || result.Parts[0].EndLine != 2 {
				t.Fatalf("selection identity changed: %+v", result.Parts)
			}
			if want == "" && !failed.Load() {
				t.Fatal("the document store read was never attempted")
			}
			fence := result.Parts[0].Fence
			for _, marker := range []string{"main-disk", "linked-disk", "main-draft", "linked-draft", "excluded-before", "excluded-after"} {
				if strings.Contains(fence, marker) != (marker == want) {
					t.Fatalf("wanted only line %q in attached content, got %q", want, fence)
				}
			}
		})
	}
	// Writable text is admitted on demand. A read-only file exercises the
	// no-document path that must still allow a saved selection.
	mainPath := filepath.Join(base.Roots[0].Path, path)
	testutil.FailErr(t, "make source read-only", os.Chmod(mainPath, 0o400))
	check("main saved without a document", main, "main-disk")
	testutil.FailErr(t, "allow editing", os.Chmod(mainPath, 0o600))
	check("main saved", main, "main-disk")
	check("linked saved", linked, "linked-disk")

	edit := func(target, line string) {
		t.Helper()
		url := "/v1/projects/" + projectID + "/editor-documents"
		doc := callJSON[wire.EditorDocument](t, srv, http.MethodPost, url+target, wire.OpenEditorDocumentRequest{
			RootID: rootID, Path: path, ClientID: "editor",
		}, http.StatusCreated)
		changed := callJSON[wire.EditorDocument](t, srv, http.MethodPut, url+"/"+doc.ID+target, wire.ReplaceEditorDocumentRequest{
			OperationID: uuid.NewString(), ClientID: "editor", ExpectedRevision: doc.Revision, Content: body(line), EOL: "lf",
		}, http.StatusOK)
		if !changed.Dirty || changed.Revision <= doc.Revision {
			t.Fatalf("document %s did not retain an unsaved edit", doc.ID)
		}
	}
	edit("?checkout_target=project", "main-draft")
	check("main draft", main, "main-draft")
	check("document read error keeps only the reference", main, "")
	check("main draft after read error", main, "main-draft")
	check("linked saved beside main draft", linked, "linked-disk")
	edit("?worktree_id="+binding.WorktreeID, "linked-draft")
	check("linked draft", linked, "linked-draft")
	check("main draft beside linked draft", main, "main-draft")
}
