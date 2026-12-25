package sourcecontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// interruptedRemovals runs a step after the host has looked for open work and
// before the project's rows go.
type interruptedRemovals struct {
	*project.SQLRegistry
	before func()
}

func (r *interruptedRemovals) Delete(ctx context.Context, id string) error {
	r.before()
	return r.SQLRegistry.Delete(ctx, id)
}

func (r *interruptedRemovals) DetachRoot(ctx context.Context, projectID, rootID string) (*project.RootChange, error) {
	r.before()
	return r.SQLRegistry.DetachRoot(ctx, projectID, rootID)
}

// An agent's edit in a file nobody has open is text no file holds. Removing its
// folder or project names the document, whenever the edit arrived.
func TestRemovalNamesTheUnsavedTextInItsWay(t *testing.T) {
	for _, arrives := range []string{"before the removal", "during the removal"} {
		for _, removal := range []string{"folder", "project"} {
			t.Run(removal+", text "+arrives, func(t *testing.T) {
				registry := &interruptedRemovals{before: func() {}}
				f := newMovedDocuments(t, func(d *hostapi.Dependencies) {
					registry.SQLRegistry = project.NewSQLRegistry(d.Core.Database)
					d.Core.Projects = registry
				})
				f.seed(t, 1, "notes.txt", "saved\n")
				d, err := f.editors.Open(t.Context(), f.project, "notes.txt", f.project.Roots[1].ID, "", "window", nil)
				testutil.FailErr(t, "open", err)
				f.editors.ForgetRemoved([]string{d.ID})
				testutil.FailErr(t, "close", f.editors.ReplaceRetention(t.Context(), f.project.ID, "window", nil, nil, nil))
				hold := func() {
					_, err := f.database.ExecContext(t.Context(), `UPDATE editor_documents SET held_agent_version_id='version' WHERE id=?`, d.ID)
					testutil.FailErr(t, "hold an agent's edit", err)
				}
				if arrives == "before the removal" {
					hold()
				} else {
					registry.before = hold
				}

				if removal == "folder" {
					requireFolderNamesDocument(t, f, d.ID)
				} else {
					requireProjectCountsDocument(t, f)
				}
				var kept int
				testutil.FailErr(t, "count documents", f.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM editor_documents WHERE id=?`, d.ID).Scan(&kept))
				if kept != 1 {
					t.Fatal("the refused removal took the document along")
				}
			})
		}
	}
}

func requireFolderNamesDocument(t *testing.T, f *movedDocuments, documentID string) {
	t.Helper()
	response := httptest.NewRecorder()
	f.srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+f.project.ID+"/roots/"+f.project.Roots[1].ID, nil))
	var refusal struct {
		Code    wire.ApiErrorCode `json:"code"`
		Message string            `json:"message"`
		Details struct {
			Documents []struct {
				DocumentID string `json:"document_id"`
				Path       string `json:"path"`
			} `json:"documents"`
		} `json:"details"`
	}
	testutil.FailErr(t, "decode refusal", json.Unmarshal(response.Body.Bytes(), &refusal))
	documents := refusal.Details.Documents
	if response.Code != http.StatusConflict || refusal.Code != wire.ApiErrorCodeRootBusy || len(documents) != 1 || documents[0].DocumentID != documentID || documents[0].Path != "notes.txt" {
		t.Fatalf("detach = %d %s", response.Code, response.Body.String())
	}
	if !strings.Contains(refusal.Message, "notes.txt") {
		t.Fatalf("the refusal does not name the file: %q", refusal.Message)
	}
}

func requireProjectCountsDocument(t *testing.T, f *movedDocuments) {
	t.Helper()
	request := wire.ProjectRemovalRequest{OperationID: uuid.NewString()}
	body, err := json.Marshal(request)
	testutil.FailErr(t, "encode request", err)
	path := "/v1/projects/" + f.project.ID + "/removals"
	response := httptest.NewRecorder()
	f.srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodPost, path, bytes.NewReader(body)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("removal = %d %s", response.Code, response.Body.String())
	}
	contractfixture.DrainBackground(t, f.srv)
	response = httptest.NewRecorder()
	f.srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodGet, path+"/"+request.OperationID, nil))
	var result wire.ProjectRemovalResult
	testutil.FailErr(t, "decode outcome", json.Unmarshal(response.Body.Bytes(), &result))
	if result.ProjectState != "retained" || result.FailureCode != string(wire.ApiErrorCodeRootBusy) || result.Documents != 1 {
		t.Fatalf("outcome = %+v", result)
	}
}
