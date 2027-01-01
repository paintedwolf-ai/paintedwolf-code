//go:build darwin || linux

package sourceapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A command that asks for what the tree already shows leaves its revision, and
// with it every held presentation and every waiting command, valid.
func TestTreeCommandWithoutEffectLeavesHeldPresentationsReadable(t *testing.T) {
	f := newScratchTree(t)
	chat := f.chat(t)
	f.write(t, chat.ID, "notes.md", "notes\n")
	view := f.open(t, chat.ID)
	folder := wire.SourceTreeAddress{RootID: f.project.Roots[0].ID, Path: "."}
	disclose := wire.SourceTreeCommand{Disclose: &wire.SourceTreeDisclose{Kind: "disclose", Disclosures: []wire.SourceTreeDisclosure{{Address: folder, Open: true}}}}
	view = f.command(t, view, disclose)
	held := view.IntentRevision
	response := callSourceViewHandlerAs(t, f.ctx, f.server.Presentation.HandleCreateSourcePresentation, f.project.ID, view.ID,
		wire.SourcePresentationCreate{OperationID: uuid.NewString(), IntentRevision: held})
	if response.Code != http.StatusCreated {
		t.Fatalf("hold presentation: %d %s", response.Code, response.Body.String())
	}
	var presentation wire.SourcePresentation
	testutil.FailErr(t, "decode presentation", json.Unmarshal(response.Body.Bytes(), &presentation))
	for name, command := range map[string]wire.SourceTreeCommand{
		"opens an open folder":   disclose,
		"reveals a shown file":   {Reveal: &wire.SourceTreeReveal{Kind: "reveal", Address: wire.SourceTreeAddress{RootID: folder.RootID, Path: "main.go"}}},
		"selects the same chat":  {SelectChat: &wire.SourceTreeSelectChat{Kind: "select_chat", ChatID: chat.ID}},
		"keeps the review scope": {Review: &wire.SourceTreeReview{Kind: "review"}},
	} {
		// Each command names the revision held since before the others ran.
		if after := f.command(t, &wire.SourceTreeView{ID: view.ID, IntentRevision: held}, command); after.IntentRevision != held {
			t.Fatalf("%s moved the revision", name)
		}
		if got := f.readRows(t, view.ID, presentation.ID); got.Code != http.StatusOK {
			t.Fatalf("%s: held rows answer %d %s", name, got.Code, got.Body.String())
		}
	}
	closed := wire.SourceTreeCommand{Disclose: &wire.SourceTreeDisclose{Kind: "disclose", Disclosures: []wire.SourceTreeDisclosure{{Address: folder}}}}
	if f.command(t, view, closed).IntentRevision == held {
		t.Fatal("closing a folder kept the revision")
	}
}

// The view moves when the chat's list of places differs, and only then.
func TestOpenTreeMovesOnlyWhenThePlacesDiffer(t *testing.T) {
	f := newScratchTree(t)
	chat := f.chat(t)
	file := f.write(t, chat.ID, "notes.md", "notes\n")
	opened := f.open(t, chat.ID)
	view, release, err := f.server.Views.sourceViewRegistry().registry.Acquire(pagedview.Scope{Person: f.person, Project: f.project.ID}, opened.ID)
	testutil.FailErr(t, "hold source view", err)
	t.Cleanup(release)
	scratch, other := filepath.Dir(file), filepath.Join(t.TempDir(), "other.md")
	testutil.FailErr(t, "write a file elsewhere", os.WriteFile(other, nil, 0o600))
	for _, step := range []struct {
		name   string
		change func() error
		moves  bool
		places int
	}{
		{"content", func() error { return os.WriteFile(file, []byte("more\n"), 0o600) }, false, 1},
		{"another entry", func() error { return os.WriteFile(filepath.Join(scratch, "second.md"), nil, 0o600) }, false, 1},
		{"a new place", func() error {
			readOpenedFile(t, callSourceViewHandlerAs(t, f.ctx, f.server.Workspace.HandleOpenOutsideFile, f.project.ID, "", wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: other}))
			return nil
		}, true, 2},
		{"content again", func() error { return os.WriteFile(other, []byte("more\n"), 0o600) }, false, 2},
		{"a place is gone", func() error { return os.Rename(scratch, scratch+"-away") }, true, 2},
		{"the place is back", func() error { return os.Rename(scratch+"-away", scratch) }, true, 2},
	} {
		before := view.intentState()
		testutil.FailErr(t, step.name, step.change())
		f.server.Trees.refreshTreeChat(f.ctx, view)
		if moved := view.intentState() != before; moved != step.moves {
			t.Fatalf("%s: moved=%t, want %t", step.name, moved, step.moves)
		}
		if got := view.outsideLocations(); len(got) != step.places {
			t.Fatalf("%s: places = %+v", step.name, got)
		}
	}
}

func (f *scratchTree) command(t *testing.T, view *wire.SourceTreeView, command wire.SourceTreeCommand) *wire.SourceTreeView {
	t.Helper()
	return readSourceViewResponse(t, callSourceViewHandlerAs(t, f.ctx, f.server.Trees.HandleApplySourceViewIntent, f.project.ID, view.ID, wire.SourceTreeViewUpdate{
		Kind: "tree", OperationID: uuid.NewString(), ExpectedIntentRevision: view.IntentRevision, Command: command,
	}), http.StatusOK).Tree
}

func (f *scratchTree) readRows(t *testing.T, viewID, presentationID string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(f.ctx, http.MethodGet, "/?offset=0&limit=50", nil)
	route := chi.NewRouteContext()
	route.URLParams.Add("id", f.project.ID)
	route.URLParams.Add("view_id", viewID)
	route.URLParams.Add("presentation_id", presentationID)
	response := httptest.NewRecorder()
	f.server.Presentation.HandleGetSourceViewRows(response, request.WithContext(context.WithValue(f.ctx, chi.RouteCtxKey, route)))
	return response
}
