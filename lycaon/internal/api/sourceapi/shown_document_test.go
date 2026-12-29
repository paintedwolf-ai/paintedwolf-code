package sourceapi

import (
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/viewstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type changingDocument struct {
	path  string
	err   error
	reads int
}

func (d *changingDocument) CurrentSnapshot(_ context.Context, projectID, docID string) (*editordoc.Document, error) {
	d.reads++
	if d.err != nil {
		return nil, d.err
	}
	if d.path == "new" {
		d.err = io.ErrUnexpectedEOF
	}
	return &editordoc.Document{ID: docID, ProjectID: projectID, RootID: "root", Path: d.path}, nil
}

func TestShownFilesShareOneObservationAcrossWindows(t *testing.T) {
	root := t.TempDir()
	views := viewstate.New(nil)
	for _, name := range []string{"left", "right"} {
		testutil.FailErr(t, "report window", views.Replace("project", "person", wire.ReplaceProjectViewRequest{
			ClientID: name,
			Editor:   &wire.ViewReportEditor{DocumentID: "doc"},
			Diff:     &wire.ViewReportPath{RootID: "root", Path: name},
		}))
	}
	d := &changingDocument{path: "old"}
	s := &shownFiles{views: views, documents: d, projects: &stubShownProjects{projects: map[string]*project.Project{
		"project": {ID: "project", Roots: []project.Root{{ID: "root", Path: root, IsPrimary: true}}},
	}}}
	check := func(paths ...string) {
		t.Helper()
		d.reads = 0
		got := s.onScreen(t.Context())
		if len(got) != len(paths) || d.reads != 1 {
			t.Errorf("read document %d times and followed %v, want one read and paths %v", d.reads, got, paths)
		}
		for _, rel := range paths {
			if _, ok := got[filepath.Join(root, rel)][shownFile{root: root, rel: rel}]; !ok {
				t.Errorf("lost watch for %s", rel)
			}
		}
	}
	check("old", "left", "right")
	d.path = "new"
	check("new", "left", "right")
	check("new", "left", "right")
	d.err = editordoc.ErrNotFound
	check("left", "right")
	d.err = io.ErrUnexpectedEOF
	check("left", "right")
}
