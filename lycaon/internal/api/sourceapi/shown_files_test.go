package sourceapi

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubShownProjects struct {
	project.Registry
	projects map[string]*project.Project
	errs     map[string]error
}

func (s *stubShownProjects) Get(_ context.Context, id string) (*project.Project, error) {
	if err, ok := s.errs[id]; ok {
		return nil, err
	}
	p, ok := s.projects[id]
	if !ok {
		return nil, project.ErrNotFound
	}
	return p, nil
}

type stubShownDocs struct {
	docs map[string]*editordoc.Document
	errs map[string]error
}

func (s *stubShownDocs) CurrentSnapshot(_ context.Context, _, docID string) (*editordoc.Document, error) {
	if err, ok := s.errs[docID]; ok {
		return nil, err
	}
	d, ok := s.docs[docID]
	if !ok {
		return nil, editordoc.ErrNotFound
	}
	return d, nil
}

func TestShownFilesOnScreenKeepsUnreadAndDropsGoneOrUnshown(t *testing.T) {
	rootDir := t.TempDir()
	const (
		projID  = "proj-1"
		rootID  = "root-1"
		docOne  = "doc-1"
		docTwo  = "doc-2"
		diffRel = "diff.txt"
	)
	p := &project.Project{
		ID:    projID,
		Roots: []projectroot.RootRef{{ID: rootID, Path: rootDir, IsPrimary: true}},
	}
	projects := &stubShownProjects{
		projects: map[string]*project.Project{projID: p},
		errs:     map[string]error{},
	}
	docs := &stubShownDocs{
		docs: map[string]*editordoc.Document{
			docOne: {ID: docOne, ProjectID: projID, RootID: rootID, Path: "one.txt"},
			docTwo: {ID: docTwo, ProjectID: projID, RootID: rootID, Path: "two.txt"},
		},
		errs: map[string]error{},
	}
	views := viewstate.New(nil)
	testutil.FailErr(t, "show doc-1", views.Replace(projID, "person-1", wire.ReplaceProjectViewRequest{
		ClientID: "win-1", Editor: &wire.ViewReportEditor{DocumentID: docOne},
	}))
	testutil.FailErr(t, "show doc-2 and diff", views.Replace(projID, "person-2", wire.ReplaceProjectViewRequest{
		ClientID: "win-2",
		Editor:   &wire.ViewReportEditor{DocumentID: docTwo},
		Diff:     &wire.ViewReportDiff{RootID: rootID, Path: diffRel},
	}))

	sf := &shownFiles{documents: docs, projects: projects, views: views}
	pathOne := filepath.Join(rootDir, "one.txt")
	pathTwo := filepath.Join(rootDir, "two.txt")
	pathDiff := filepath.Join(rootDir, diffRel)

	// Initial readable pass tracks both documents and the diff.
	got := sf.onScreen(t.Context())
	if len(got) != 3 || got[pathOne].rel != "one.txt" || got[pathTwo].rel != "two.txt" || got[pathDiff].rel != diffRel {
		t.Fatalf("initial onScreen = %+v, want all three", got)
	}

	// Transient document read error on doc-1 keeps doc-1 alongside doc-2 and diff.
	docs.errs[docOne] = errors.New("temporary doc read failure")
	got = sf.onScreen(t.Context())
	if _, ok := got[pathOne]; !ok {
		t.Fatalf("transient doc read error dropped %s: %+v", pathOne, got)
	}
	if _, ok := got[pathTwo]; !ok {
		t.Fatalf("transient doc read error dropped %s: %+v", pathTwo, got)
	}
	delete(docs.errs, docOne)

	// Transient project read error keeps still-shown docs and diff, while dropping
	// a document that is no longer shown.
	testutil.FailErr(t, "clear win-1", views.Replace(projID, "person-1", wire.ReplaceProjectViewRequest{ClientID: "win-1"}))
	projects.errs[projID] = errors.New("temporary project read failure")
	got = sf.onScreen(t.Context())
	if _, ok := got[pathOne]; ok {
		t.Fatalf("unshown doc-1 was kept during project read error: %+v", got)
	}
	if _, ok := got[pathTwo]; !ok {
		t.Fatalf("transient project read error dropped still-shown %s: %+v", pathTwo, got)
	}
	if _, ok := got[pathDiff]; !ok {
		t.Fatalf("transient project read error dropped still-shown %s: %+v", pathDiff, got)
	}
	delete(projects.errs, projID)

	// Explicit editordoc.ErrNotFound drops doc-2 while keeping the diff.
	docs.errs[docTwo] = editordoc.ErrNotFound
	got = sf.onScreen(t.Context())
	if _, ok := got[pathTwo]; ok {
		t.Fatalf("editordoc.ErrNotFound did not drop %s: %+v", pathTwo, got)
	}
	if _, ok := got[pathDiff]; !ok {
		t.Fatalf("diff should remain while project is present: %+v", got)
	}
	delete(docs.errs, docTwo)

	// Explicit project.ErrNotFound drops remaining entries for the project.
	projects.errs[projID] = project.ErrNotFound
	got = sf.onScreen(t.Context())
	if len(got) != 0 {
		t.Fatalf("project.ErrNotFound left %+v, want empty", got)
	}
}
