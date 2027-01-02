package watchqueries

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A change reaches every reader whose root shares a directory or a repository
// with the changed place, and no other. A place that is not known reaches all.
func TestSubscriptionScopesFollowSharedFiles(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "base", err)
	dir := func(name string) string { return filepath.Join(base, name) }
	for _, name := range []string{"repo/lib", "plain/inner", "other"} {
		testutil.FailErr(t, "make "+name, os.MkdirAll(dir(name), 0o755))
	}
	testutil.FailErr(t, "seed", os.WriteFile(dir("repo/lib/a.txt"), []byte("a\n"), 0o644))
	gittest.InitCommit(t, dir("repo"), "first")
	gittest.Run(t, dir("repo"), "worktree", "add", "-b", "side", dir("side"))
	root := func(id, path string) project.Root { return project.Root{ID: id, Path: dir(path)} }
	projects := []project.Project{
		{ID: "p", Roots: []project.Root{root("lib", "repo/lib"), root("plain", "plain")}},
		{ID: "worktree", Roots: []project.Root{root("side", "side")}},
		{ID: "nested", Roots: []project.Root{root("inner", "plain/inner")}},
		{ID: "apart", Roots: []project.Root{root("other", "other")}},
	}
	all := []string{"lib", "plain", "side", "inner", "other"}
	source := func(project string, resync, git bool, roots ...string) wire.EventEnvelope {
		event := wire.SourceChangesEvent{ProjectID: project, Resync: resync, GitChanged: git}
		for _, id := range roots {
			event.Changes = append(event.Changes, wire.SourceChange{RootID: id, Path: "x"})
		}
		data, err := json.Marshal(event)
		testutil.FailErr(t, "event", err)
		return wire.EventEnvelope{Topic: wire.EventTopicSourceChanged, Data: data}
	}
	for _, tc := range []struct {
		name  string
		event wire.EventEnvelope
		want  []string
	}{
		{"file in a repository", source("p", false, false, "lib"), []string{"lib", "side"}},
		{"file in a plain folder", source("p", false, false, "plain"), []string{"plain", "inner"}},
		{"file in a linked worktree", source("worktree", false, false, "side"), []string{"lib", "side"}},
		{"file in an unrelated project", source("apart", false, false, "other"), []string{"other"}},
		{"resync", source("p", true, false), []string{"lib", "plain", "side", "inner"}},
		{"commit beside a file", source("p", false, true, "plain"), []string{"lib", "plain", "side", "inner"}},
		{"detached root", source("p", false, false, "gone"), all},
		{"unknown project", source("deleted", false, false, "lib"), all},
		{"unreadable event", wire.EventEnvelope{Topic: wire.EventTopicSourceChanged, Data: []byte("{")}, all},
	} {
		scopes := scopesOfChange(placeOfEvent(tc.event), projects)
		var reached []string
		for _, p := range projects {
			for _, r := range p.Roots {
				if slices.ContainsFunc(scopes, func(s observedStore) bool { return s.reaches(observedStore{project: p.ID, root: r.ID, session: "s"}) }) {
					reached = append(reached, r.ID)
				}
			}
		}
		if !slices.Equal(reached, tc.want) {
			t.Errorf("%s reached %v, want %v", tc.name, reached, tc.want)
		}
	}
}

// A scan in a folder reaches the projects that hold the folder and those that
// share any folder with one of them. A folder that nobody holds reaches all.
func TestWatchedScansReachTheProjectsOfTheirFolder(t *testing.T) {
	folder := func(name string) project.Root { return project.Root{ID: name, Path: filepath.Join(t.TempDir(), name)} }
	shared, second, apart, outside := folder("shared"), folder("second"), folder("apart"), project.Root{ID: "outside"}
	projects := []project.Project{
		{ID: "p", Roots: []project.Root{shared, outside}},
		{ID: "both", Roots: []project.Root{shared, second, outside}},
		{ID: "apart", Roots: []project.Root{apart, outside}},
	}
	pump := &Queries{projects: func(context.Context) ([]project.Project, error) { return projects, nil }}
	for _, tc := range []struct {
		row  db.WakeWorkRow
		want []string
	}{
		{db.WakeWorkRow{Folder: second.Path}, []string{"p", "both"}},
		{db.WakeWorkRow{Folder: apart.Path}, []string{"apart"}},
		{db.WakeWorkRow{Folder: filepath.Join(t.TempDir(), "gone")}, []string{""}},
		{db.WakeWorkRow{ProjectID: "p"}, []string{"p"}},
		{db.WakeWorkRow{}, []string{""}},
	} {
		var reached []string
		for _, row := range pump.byProject(t.Context(), []db.WakeWorkRow{tc.row}) {
			reached = append(reached, row.ProjectID)
		}
		if !slices.Equal(reached, tc.want) {
			t.Errorf("%+v reached %q, want %q", tc.row, reached, tc.want)
		}
	}
}

// A file's change leaves the branches alone, so it wakes git_status and not
// git_refs. A moved branch and an event that lost its detail wake both.
func TestWatchedRefsChangeOnlyWithTheRepository(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		refs bool
	}{
		{"file", `{"project_id":"p","changes":[{"root_id":"r","path":"a"}]}`, false},
		{"commit", `{"project_id":"p","git_changed":true}`, true},
		{"resync", `{"project_id":"p","resync":true}`, true},
		{"unreadable", `{`, true},
	} {
		stores := observedStoresForEvent(wire.EventEnvelope{Topic: wire.EventTopicSourceChanged, Data: []byte(tc.data)})
		if !slices.Contains(stores, repositoryStore) || slices.Contains(stores, repositoryRefsStore) != tc.refs {
			t.Errorf("%s advances %v", tc.name, stores)
		}
	}
}
