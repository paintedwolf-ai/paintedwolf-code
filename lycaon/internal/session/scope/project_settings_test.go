package scope

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failingProjects struct{}

func (failingProjects) Get(context.Context, string) (*project.Project, error) {
	return nil, errors.New("disk I/O error")
}

// Every settings lookup of a session reports a project it could not read, and
// answers "none" only for one that was read or is not recorded.
func TestSettingsLookupsReportAProjectTheyCouldNotRead(t *testing.T) {
	trust, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "trust store", err)
	root := t.TempDir()
	recorded := fakeProjects{}
	for id, on := range map[string]bool{"on": true, "off": false} {
		recorded[id] = &project.Project{ID: id, RootsGeneration: 1,
			Roots: []project.Root{{ID: "r-" + id, ProjectID: id, Path: root, IsPrimary: true}},
			TrustEnabled: map[string]bool{
				projectcontrib.SurfaceProjectSettings: on,
				projectcontrib.SurfacePromptOverrides: on,
			}}
	}
	lookups := map[string]func(*Service, *api.Session) (bool, error){
		"SettingsPath": func(s *Service, sess *api.Session) (bool, error) {
			path, err := s.SettingsPath(t.Context(), sess)
			return path != "", err
		},
		"SettingsRoots": func(s *Service, sess *api.Session) (bool, error) {
			roots, err := s.SettingsRoots(t.Context(), sess)
			return len(roots) > 0, err
		},
		"PromptRoots": func(s *Service, sess *api.Session) (bool, error) {
			roots, err := s.PromptRoots(t.Context(), sess)
			return len(roots) > 0, err
		},
	}
	for _, tc := range []struct {
		name     string
		projects project.Getter
		id       string
		some     bool
		unread   bool
	}{
		{name: "applies", projects: recorded, id: "on", some: true},
		{name: "does not apply", projects: recorded, id: "off"},
		{name: "not recorded", projects: recorded, id: "gone"},
		{name: "not read", projects: failingProjects{}, id: "on", unread: true},
	} {
		sess := &api.Session{ID: "s1", ProjectID: tc.id, WorkspacePath: root, WorkspaceRootID: "r-" + tc.id}
		svc := New(fakeScopeStore{sessions: map[string]*api.Session{sess.ID: sess}})
		svc.SetProjects(tc.projects)
		svc.SetTrust(trust)
		for name, lookup := range lookups {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				some, err := lookup(svc, sess)
				if some != tc.some || isUnread(err) != tc.unread || (err != nil) != tc.unread {
					t.Fatalf("some = %t, %v", some, err)
				}
			})
		}
	}
}

func isUnread(err error) bool {
	var unread *noticeerr.UnreadError
	return errors.As(err, &unread)
}
