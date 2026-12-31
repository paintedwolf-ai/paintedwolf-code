package sourcecontracts

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestGoToDefinitionReadsWhatThePersonTyped(t *testing.T) {
	f := contractfixture.NewSourceContentFixture(t, []byte("text\n"))
	root := f.Project.Roots[0]
	for name, text := range map[string]string{
		"app.py": "from first import run\nrun()\nmissing.close()\n", "first.py": "def run(): return 1\n",
		"second.py": "def run(): return 2\n", "file.py": "class File:\n    def close(self): pass\n",
	} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root.Path, name), []byte(text), 0o600))
	}
	testutil.FailErr(t, "list the folder", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), f.Project.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))
	ask := func(symbol string, line, column int) wire.SourceDefinitionResponse {
		t.Helper()
		w := contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost, f.Url+"/source/definition", wire.SourceDefinitionRequest{
			RootID: root.ID, Path: "app.py", Symbol: symbol, Line: line, Column: column,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("definition status=%d body=%s", w.Code, w.Body.String())
		}
		var out wire.SourceDefinitionResponse
		testutil.FailErr(t, "decode definition", json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}
	expect := func(got wire.SourceDefinitionResponse, path string, line int) {
		t.Helper()
		if len(got.Candidates) != 1 || got.Truncated || got.Candidates[0].Path != path || got.Candidates[0].Line != line {
			t.Fatalf("definition = %+v, want %s:%d", got, path, line)
		}
	}
	expect(ask("run", 2, 1), "first.py", 1)
	expect(ask("close", 3, 9), "file.py", 2)

	doc := contractfixture.DecodeSourceDocument(t, contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost, f.Url+"/editor-documents?checkout_target=project", wire.OpenEditorDocumentRequest{
		Path: "app.py", RootID: root.ID, ClientID: "window",
	}))
	_, err := f.Server.Sources.Editor.EditorDocuments.ReplaceSnapshot(t.Context(), doc.ID, f.Project.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
		Content:         "from second import run\n\n\nrun()\n", EOL: "lf",
	})
	testutil.FailErr(t, "type", err)
	expect(ask("run", 4, 1), "second.py", 1)
}
