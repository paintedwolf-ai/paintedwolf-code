package searchadmin

import (
	"context"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type matchedLine struct {
	path string
	line int
}

func (f *draftSearchFixture) typeText(t *testing.T, p *project.Project, path, text string) *editordoc.Document {
	t.Helper()
	d, err := f.editors.Open(t.Context(), p, path, p.Roots[0].ID, "", "window", nil)
	testutil.FailErr(t, "open "+path, err)
	d, err = f.editors.ReplaceSnapshot(t.Context(), d.ID, p.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision},
		Content:         text, EOL: "lf",
	})
	testutil.FailErr(t, "type in "+path, err)
	return d
}

func (f *draftSearchFixture) listed(t *testing.T, ctx context.Context, p *project.Project, word string) map[matchedLine]bool {
	t.Helper()
	found := map[matchedLine]bool{}
	for _, hit := range f.searchCode(t, ctx, "/v1/search", p.ID, "kind:code "+word, wire.SearchBudgetInteractive).Hits {
		found[matchedLine{hit.Path, hit.Line}] = true
	}
	return found
}

// What search lists is what the preview shows and what the replacement
// changes, whether a file is closed, open, or open with unsaved text.
func TestReplacementChangesTheTextThatSearchLists(t *testing.T) {
	f := newDraftSearchFixture(t)
	ctx := people.WithCaller(t.Context(), f.owner)
	p := f.addProject(t, "replace", "root", map[string]string{
		"closed.txt":    "alpha closed\n",
		"typed.txt":     "alpha saved\n",
		"only-disk.txt": "alpha was here\n",
		"only-open.txt": "nothing\n",
	})
	typed := f.typeText(t, p, "typed.txt", "mine above\nalpha typed\nmine below\n")
	removed := f.typeText(t, p, "only-disk.txt", "removed the word\n")
	added := f.typeText(t, p, "only-open.txt", "nothing\nalpha added\n")

	listed := f.listed(t, ctx, p, "alpha")
	want := map[matchedLine]bool{{"closed.txt", 1}: true, {"typed.txt", 2}: true, {"only-open.txt", 2}: true}
	if !maps.Equal(listed, want) {
		t.Fatalf("search listed %v, want %v", listed, want)
	}

	preview := decodeOK[wire.SearchReplacePreviewResponse](t, f.postAs(t, ctx, "/v1/search/replace/preview", jsonBody(t, wire.SearchReplacePreviewRequest{
		Query: "kind:code alpha", Replacement: "beta", OriginProjectID: p.ID, CaseSensitive: true,
	})))
	previewed := map[matchedLine]bool{}
	apply := wire.SearchReplaceApplyRequest{
		OperationID: uuid.NewString(), Query: "kind:code alpha", Replacement: "beta", OriginProjectID: p.ID, CaseSensitive: true,
	}
	for _, file := range preview.Files {
		selected := wire.SearchReplaceApplyFile{RootID: file.RootID, Path: file.Path, SHA256: file.SHA256}
		for i, hunk := range file.Hunks {
			previewed[matchedLine{file.Path, hunk.Line}] = true
			selected.Hunks = append(selected.Hunks, i)
		}
		apply.Files = append(apply.Files, selected)
	}
	if !maps.Equal(previewed, listed) {
		t.Fatalf("the preview shows %v, search listed %v", previewed, listed)
	}

	var first *httptest.ResponseRecorder
	for range 2 { // A repeated request answers the same and changes nothing more.
		response := f.postAs(t, ctx, "/v1/search/replace/apply", jsonBody(t, apply))
		for _, file := range decodeOK[wire.SearchReplaceApplyResponse](t, response).Files {
			if !file.Applied {
				t.Fatalf("replacement left %s: %s", file.Path, file.Reason)
			}
		}
		if first != nil && first.Body.String() != response.Body.String() {
			t.Fatalf("repeated request answered %s, first %s", response.Body, first.Body)
		}
		first = response
	}
	if replaced := f.listed(t, ctx, p, "beta"); !maps.Equal(replaced, listed) {
		t.Fatalf("the replacement changed %v, search listed %v", replaced, listed)
	}
	for id, text := range map[string]string{
		typed.ID:   "mine above\nbeta typed\nmine below\n",
		added.ID:   "nothing\nbeta added\n",
		removed.ID: "removed the word\n",
	} {
		d, err := f.editors.CurrentSnapshot(t.Context(), p.ID, id)
		testutil.FailErr(t, "read document", err)
		if d.Draft != text {
			t.Fatalf("%s holds %q, want %q", d.Path, d.Draft, text)
		}
	}
	closed, err := os.ReadFile(filepath.Join(p.Roots[0].Path, "closed.txt"))
	testutil.FailErr(t, "read closed file", err)
	if string(closed) != "beta closed\n" {
		t.Fatalf("closed file holds %q", closed)
	}
}
