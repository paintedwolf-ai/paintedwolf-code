package hostcontracts

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// unsavedDraft opens a file and types text into it without saving.
func unsavedDraft(t *testing.T, f contractfixture.SourceContentFixture, rootID, path, text string) wire.EditorDocument {
	t.Helper()
	documents := f.Url + "/editor-documents"
	opened := contractfixture.DecodeSourceDocument(t, contractfixture.SourceJSONRequest(t, f.Server, http.MethodPost,
		documents+"?checkout_target=project", wire.OpenEditorDocumentRequest{Path: path, RootID: rootID, ClientID: "window"}))
	draft := contractfixture.DecodeSourceDocument(t, contractfixture.SourceJSONRequest(t, f.Server, http.MethodPut,
		documents+"/"+opened.ID, wire.ReplaceEditorDocumentRequest{
			OperationID: uuid.NewString(), ClientID: "window", ExpectedRevision: opened.Revision, Content: text, EOL: "lf",
		}))
	if !draft.Dirty {
		t.Fatalf("draft of %s is not unsaved: %+v", path, draft)
	}
	return draft
}

func requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read the file on disk", err)
	if string(got) != want {
		t.Fatalf("%s = %q, want the saved text %q", path, got, want)
	}
}

// settleRemoval deletes a project and returns what the person is told at the end.
func settleRemoval(t *testing.T, srv *hostapi.Server, projectID string, req wire.ProjectRemovalRequest) wire.ProjectRemovalResult {
	t.Helper()
	removals := "/v1/projects/" + projectID + "/removals"
	accepted := contractfixture.SourceJSONRequest(t, srv, http.MethodPost, removals, req)
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("removal = %d %s", accepted.Code, accepted.Body.String())
	}
	contractfixture.DrainBackground(t, srv)
	return getAuthedJSON[wire.ProjectRemovalResult](t, srv, removals+"/"+req.OperationID, http.StatusOK)
}

// Deleting a project throws unsaved text away, so it needs a confirmation that
// names exactly the drafts open at that moment. Saved files stay on disk.
func TestDeletingAProjectNeedsConfirmationForEachUnsavedDraft(t *testing.T) {
	f := contractfixture.NewSourceContentFixture(t, []byte("saved first\n"))
	root := f.Project.Roots[0]
	second := filepath.Join(root.Path, "second.txt")
	testutil.FailErr(t, "write the second file", os.WriteFile(second, []byte("saved second\n"), 0o600))
	firstDraft := unsavedDraft(t, f, root.ID, "content.txt", "typed first\n")

	held := settleRemoval(t, f.Server, f.Project.ID, wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
	if held.ProjectState != "retained" || held.FailureCode != string(wire.ApiErrorCodeRootBusy) ||
		!slices.Equal(held.DocumentPaths, []string{"content.txt"}) || held.DependentsDigest == "" {
		t.Fatalf("deletion with an unsaved draft = %+v, want it held up by content.txt", held)
	}

	secondDraft := unsavedDraft(t, f, root.ID, "second.txt", "typed second\n")
	stale := settleRemoval(t, f.Server, f.Project.ID, wire.ProjectRemovalRequest{
		OperationID: uuid.NewString(), Force: true, DependentsDigest: held.DependentsDigest,
	})
	if stale.ProjectState != "retained" || stale.FailureCode != string(wire.ApiErrorCodeRootBusy) ||
		!slices.Equal(stale.DocumentPaths, []string{"content.txt", "second.txt"}) || stale.DependentsDigest == held.DependentsDigest {
		t.Fatalf("deletion confirmed before the second draft = %+v, want both drafts named again", stale)
	}
	if first, other := f.Text(t, firstDraft), f.Text(t, secondDraft); first != "typed first\n" || other != "typed second\n" {
		t.Fatalf("drafts after the refused deletion = %q and %q", first, other)
	}

	deleted := settleRemoval(t, f.Server, f.Project.ID, wire.ProjectRemovalRequest{
		OperationID: uuid.NewString(), Force: true, DependentsDigest: stale.DependentsDigest,
	})
	if deleted.ProjectState != "deleted" || deleted.FailureCode != "" {
		t.Fatalf("confirmed deletion = %+v, want deleted", deleted)
	}
	getAuthedJSON[wire.ErrorResponse](t, f.Server, f.Url, http.StatusNotFound)
	requireFile(t, f.Path, "saved first\n")
	requireFile(t, second, "saved second\n")
}

// Detaching a folder is held up only by the drafts in that folder, and takes
// only those: the other folder keeps its unsaved text.
func TestDetachingAFolderNeedsConfirmationForItsUnsavedDraft(t *testing.T) {
	f := contractfixture.NewSourceContentFixture(t, []byte("saved\n"))
	kept := f.Project.Roots[0]
	folder := t.TempDir()
	note := filepath.Join(folder, "note.txt")
	testutil.FailErr(t, "write the note", os.WriteFile(note, []byte("saved note\n"), 0o600))
	attached, err := f.Server.Sources.Workspace.ProjectRegistry.AttachRoot(t.Context(), f.Project.ID,
		project.AttachRootParams{Path: folder, Label: "notes"})
	testutil.FailErr(t, "attach the folder", err)
	keptDraft := unsavedDraft(t, f, kept.ID, "content.txt", "typed\n")
	unsavedDraft(t, f, attached.Added.ID, "note.txt", "typed note\n")

	detach := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.Server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodDelete, f.Url+"/roots/"+attached.Added.ID+query, nil))
		contractfixture.DrainBackground(t, f.Server)
		return w
	}
	var digest string
	for _, query := range []string{"", "?force=true"} {
		w := detach(query)
		refused := contractfixture.DecodeErr(t, w)
		digest, _ = refused.Details["dependents_digest"].(string)
		documents, _ := refused.Details["documents"].([]any)
		if w.Code != http.StatusConflict || refused.Code != wire.ApiErrorCodeRootBusy || digest == "" || len(documents) != 1 {
			t.Fatalf("unconfirmed detach %q = %d %s, want it held up by one draft", query, w.Code, w.Body.String())
		}
		if document, _ := documents[0].(map[string]any); document["path"] != "note.txt" {
			t.Fatalf("detach %q names %v, want note.txt", query, documents[0])
		}
	}
	if roots := getAuthedJSON[wire.Project](t, f.Server, f.Url, http.StatusOK).Roots; len(roots) != 2 {
		t.Fatalf("folders after the refused detach = %+v, want both", roots)
	}

	if w := detach("?force=true&dependents_digest=" + url.QueryEscape(digest)); w.Code != http.StatusNoContent {
		t.Fatalf("confirmed detach = %d %s", w.Code, w.Body.String())
	}
	if roots := getAuthedJSON[wire.Project](t, f.Server, f.Url, http.StatusOK).Roots; len(roots) != 1 || roots[0].ID != kept.ID {
		t.Fatalf("folders after the detach = %+v, want only the other one", roots)
	}
	requireFile(t, note, "saved note\n")
	if got := f.Text(t, keptDraft); got != "typed\n" {
		t.Fatalf("draft in the other folder = %q", got)
	}
}

// A cancel that can no longer stop the deletion says so, and tells a deletion
// past its last safe moment, one that ended and one that never was apart.
func TestCancelingAProjectRemovalThatCannotBeStopped(t *testing.T) {
	f := contractfixture.NewSourceContentFixture(t, []byte("saved\n"))
	cancel := func(projectID, operationID string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		f.Server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+projectID+"/removals/"+operationID, nil))
		return w
	}
	refusal := func(w *httptest.ResponseRecorder, want wire.ApiErrorCode) string {
		t.Helper()
		refused := contractfixture.DecodeErr(t, w)
		if w.Code != want.HTTPStatus() || refused.Code != want {
			t.Fatalf("cancel = %d %s, want %s", w.Code, w.Body.String(), want)
		}
		reason, _ := refused.Details["reason"].(string)
		return reason
	}

	failed := uuid.NewString()
	late := make(chan *httptest.ResponseRecorder, 1)
	removal := f.Server.Admin.Project.Removal
	registry := removal.Registry
	removal.Registry = removalWatchRegistry{
		Registry:     registry,
		beforeDelete: func() { late <- cancel(f.Project.ID, failed) },
		failure:      errors.New("deletion failed"),
	}
	interrupted := settleRemoval(t, f.Server, f.Project.ID, wire.ProjectRemovalRequest{OperationID: failed})
	if interrupted.ProjectState != "retained" || interrupted.Reason != projectremoval.PartialDeletionRetainedReason {
		t.Fatalf("deletion that failed after the late cancel = %+v, want a partial deletion and no cancellation", interrupted)
	}
	var started string
	select {
	case w := <-late:
		started = refusal(w, wire.ApiErrorCodeProjectBusy)
	default:
		t.Fatal("removal never reached the deletion of the project")
	}
	ended := refusal(cancel(f.Project.ID, failed), wire.ApiErrorCodeProjectBusy)
	if started == "" || ended == "" || started == ended {
		t.Fatalf("a started and an ended deletion are not told apart: %q and %q", started, ended)
	}
	refusal(cancel(f.Project.ID, uuid.NewString()), wire.ApiErrorCodeProjectRemovalNotFound)
	refusal(cancel(uuid.NewString(), failed), wire.ApiErrorCodeProjectNotFound)

	removal.Registry = registry
	finished := uuid.NewString()
	if got := settleRemoval(t, f.Server, f.Project.ID, wire.ProjectRemovalRequest{OperationID: finished}); got.ProjectState != "deleted" {
		t.Fatalf("second deletion = %+v, want deleted", got)
	}
	if got := refusal(cancel(f.Project.ID, finished), wire.ApiErrorCodeProjectBusy); got != ended {
		t.Fatalf("cancel after the project is gone = %q, want %q", got, ended)
	}
}
