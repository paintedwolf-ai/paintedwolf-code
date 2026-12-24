package hostcontracts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestReplacementInAnOpenDocumentKeepsUnsavedTextAndHistory(t *testing.T) {
	beforeBytes := []byte("top\nmiddle alpha\nbottom\n")
	beforeHash := sha256.Sum256(beforeBytes)
	beforeHex := hex.EncodeToString(beforeHash[:])

	typedBytes := []byte("top [draft]\nmiddle alpha\nbottom\n")
	typedHash := sha256.Sum256(typedBytes)
	typedHex := hex.EncodeToString(typedHash[:])

	afterBytes := []byte("top [draft]\nmiddle beta\nbottom\n")
	afterHash := sha256.Sum256(afterBytes)
	afterHex := hex.EncodeToString(afterHash[:])

	f := contractfixture.NewSourceContentFixture(t, beforeBytes)
	root := f.Project.Roots[0]
	testutil.FailErr(t, "settle source inventory",
		catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), f.Project.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))

	// 1. Open and inject a dirty unsaved draft.
	opened := f.Open(t)
	putW := contractfixture.SourceJSONRequest(t, f.Server, http.MethodPut, f.Url+"/editor-documents/"+opened.ID, wire.ReplaceEditorDocumentRequest{
		OperationID:      uuid.NewString(),
		ClientID:         "window",
		ExpectedRevision: opened.Revision,
		Content:          string(typedBytes),
		EOL:              "lf",
		MixedEOL:         false,
	})
	drafted := contractfixture.DecodeSourceDocument(t, putW)
	if !drafted.Dirty {
		t.Fatalf("expected dirty draft, got %+v", drafted)
	}

	// Opening the document can schedule degraded-watch recovery (#3252), which
	// binds the watch, resyncs uncovered roots, and refreshes the source catalog.
	// Drain admitted server background work and await the refreshed index before
	// requesting the replace preview.
	testutil.FailErr(t, "drain background after draft open", f.Server.WaitForBackground(t.Context()))
	testutil.FailErr(t, "settle source inventory after watch bind",
		catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), f.Project.ID, sourcecatalog.Root{ID: root.ID, Path: root.Path}))

	// 2. Preview and apply replacement across files via public HTTP routes.
	previewW := contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost, "/v1/search/replace/preview", wire.SearchReplacePreviewRequest{
		Query:           "alpha",
		Replacement:     "beta",
		OriginProjectID: f.Project.ID,
		CaseSensitive:   true,
	})
	if previewW.Code != http.StatusOK {
		t.Fatalf("preview status = %d body = %s", previewW.Code, previewW.Body.String())
	}
	var preview wire.SearchReplacePreviewResponse
	testutil.FailErr(t, "decode preview", json.Unmarshal(previewW.Body.Bytes(), &preview))
	if len(preview.Files) != 1 {
		t.Fatalf("unexpected preview: state=%q issues=%+v files=%+v", preview.State, preview.Issues, preview.Files)
	}

	batchID := uuid.NewString()
	applyW := contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost, "/v1/search/replace/apply", wire.SearchReplaceApplyRequest{
		OperationID:     batchID,
		Query:           "alpha",
		Replacement:     "beta",
		OriginProjectID: f.Project.ID,
		CaseSensitive:   true,
		Files: []wire.SearchReplaceApplyFile{
			{RootID: preview.Files[0].RootID, Path: preview.Files[0].Path, SHA256: preview.Files[0].SHA256, Hunks: []int{0}},
		},
	})
	if applyW.Code != http.StatusOK {
		t.Fatalf("apply status = %d body = %s", applyW.Code, applyW.Body.String())
	}

	// 3. Verify intended persistent bytes on disk.
	diskAfter, err := os.ReadFile(filepath.Join(root.Path, "content.txt"))
	testutil.FailErr(t, "read disk after replace", err)
	if string(diskAfter) != string(afterBytes) {
		t.Fatalf("disk after replace = %q, want %q", diskAfter, afterBytes)
	}

	// 4. Reopen under the public route and verify that the document holds the saved text.
	reopened := f.Open(t)
	if reopened.ID != drafted.ID || reopened.FileID != drafted.FileID {
		t.Fatalf("reopened identity mismatch: got %+v want id=%s file_id=%s", reopened, drafted.ID, drafted.FileID)
	}
	if reopened.Dirty || reopened.BaseSHA256 != afterHex {
		t.Fatalf("reopened state = dirty:%v base_sha256:%s, want dirty:false base_sha256:%s", reopened.Dirty, reopened.BaseSHA256, afterHex)
	}
	if got := f.Text(t, reopened); got != string(afterBytes) {
		t.Fatalf("reopened text = %q, want %q", got, afterBytes)
	}

	// 5. The typed text and the replacement are separate versions of the person, only the replacement in the batch.
	vqs := url.Values{"file_id": {reopened.FileID}, "lane": {"retained"}, "limit": {"20"}}
	versW := httptest.NewRecorder()
	f.Server.ServeHTTP(versW, contractfixture.NewAuthedRequest(http.MethodGet, f.Url+"/source/versions?"+vqs.Encode(), nil))
	if versW.Code != http.StatusOK {
		t.Fatalf("versions status = %d body = %s", versW.Code, versW.Body.String())
	}
	var versResp struct {
		Versions []struct {
			ID            string `json:"id"`
			ContentSHA256 string `json:"content_sha256"`
			Origin        string `json:"origin"`
			BatchID       string `json:"batch_id"`
		} `json:"versions"`
	}
	testutil.FailErr(t, "decode versions", json.Unmarshal(versW.Body.Bytes(), &versResp))
	var beforeVerID string
	var sawTyped, sawReplacement bool
	for _, v := range versResp.Versions {
		sawTyped = sawTyped || v.ContentSHA256 == typedHex && v.Origin == "user" && v.BatchID == ""
		sawReplacement = sawReplacement || v.ContentSHA256 == afterHex && v.Origin == "user" && v.BatchID == batchID
		if v.ContentSHA256 == beforeHex {
			beforeVerID = v.ID
		}
	}
	if !sawTyped || !sawReplacement || beforeVerID == "" {
		t.Fatalf("expected the original, the typed and the replaced version, got %+v", versResp.Versions)
	}

	restoreW := contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost, f.Url+"/source/versions/"+beforeVerID+"/restore", map[string]any{
		"operation_id": uuid.NewString(),
		"file_id":      reopened.FileID,
		"root_id":      root.ID,
		"path":         "content.txt",
		"base":         map[string]any{"state": "content", "sha256": afterHex},
	})
	if restoreW.Code != http.StatusOK {
		t.Fatalf("restore status = %d body = %s", restoreW.Code, restoreW.Body.String())
	}
	restoredDisk, err := os.ReadFile(filepath.Join(root.Path, "content.txt"))
	testutil.FailErr(t, "read disk after restore", err)
	if string(restoredDisk) != string(beforeBytes) {
		t.Fatalf("restored disk = %q, want %q", restoredDisk, beforeBytes)
	}
}
