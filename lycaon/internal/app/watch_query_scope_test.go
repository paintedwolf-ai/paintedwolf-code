package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
