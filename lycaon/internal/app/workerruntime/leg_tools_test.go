package workerruntime

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/project"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A worker leg names exactly what its request offers: skills_read only when
// the compiled catalog holds a skill and watch_control only for an actionable watch.
func TestOfferedLegToolsFollowSkillsAndWatches(t *testing.T) {
	metas := []tools.ToolMeta{{Name: "command"}, {Name: "skills_read"}, {Name: " "}, {Name: "complete_leg"}, {Name: "watch_control"}}
	for _, tc := range []struct {
		name    string
		machine inject.Machine
		watches bool
		want    []string
	}{
		{"empty catalog", inject.Machine{ProfileID: "explore_readonly", SkillCount: 0}, false, []string{"command", "complete_leg"}},
		{"catalog with a skill", inject.Machine{ProfileID: "explore_readonly", SkillCount: 1}, false, []string{"command", "skills_read", "complete_leg"}},
		{"machine not compiled", inject.Machine{}, false, []string{"command", "skills_read", "complete_leg"}},
		{"actionable watch", inject.Machine{ProfileID: "explore_readonly"}, true, []string{"command", "complete_leg", "watch_control"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := offeredLegTools(metas, tc.machine, tc.watches); !slices.Equal(got, tc.want) {
				t.Fatalf("offered leg tools = %v, want %v", got, tc.want)
			}
		})
	}
}

type stubLegToolLister struct {
	metas []tools.ToolMeta
}

func (s stubLegToolLister) Invoke(context.Context, string, map[string]any, tools.ToolContext) (string, error) {
	return "", nil
}

func (s stubLegToolLister) List(context.Context, platform.ToolFilter) ([]tools.ToolMeta, error) {
	return s.metas, nil
}

type stubLegProjects struct {
	proj *project.Project
	err  error
}

func (s stubLegProjects) Get(context.Context, string) (*project.Project, error) {
	return s.proj, s.err
}

func TestListLegToolsPropagatesPolicyAndMachineErrors(t *testing.T) {
	noWatches := func(context.Context, string) bool { return false }
	if got, err := listLegTools(t.Context(), nil, nil, noWatches, nil, "explore_readonly"); err != nil || got != nil {
		t.Fatalf("nil session = (%v, %v), want (nil, nil)", got, err)
	}

	sess := &wire.Session{ID: "worker-1", ParentSessionID: "coord-1", ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	lister := stubLegToolLister{metas: []tools.ToolMeta{{Name: "read"}, {Name: "complete_leg"}}}
	rootErr := errors.New("root count failed")
	failRoot := true
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister: lister,
		ProjectRootCount: func(context.Context, *wire.Session) (int, error) {
			if failRoot {
				return 0, rootErr
			}
			return 1, nil
		},
	})

	machineErr := errors.New("project read failed")
	projects := &stubLegProjects{err: machineErr}
	scopeSvc := sessionscope.New(nil)
	scopeSvc.SetProjects(projects)
	profSvc := profiles.New(nil, &sessioncatalog.Service{}, scopeSvc)

	if _, err := listLegTools(t.Context(), policy, profSvc, noWatches, sess, "explore_readonly"); !errors.Is(err, rootErr) {
		t.Fatalf("policy error = %v, want %v", err, rootErr)
	}

	failRoot = false
	if _, err := listLegTools(t.Context(), policy, profSvc, noWatches, sess, "explore_readonly"); !errors.Is(err, machineErr) {
		t.Fatalf("machine error = %v, want %v", err, machineErr)
	}

	projects.err = nil
	projects.proj = &project.Project{ID: "proj-1", Roots: []project.Root{{Path: sess.WorkspacePath}}}
	got, err := listLegTools(t.Context(), policy, profSvc, noWatches, sess, "explore_readonly")
	if err != nil {
		t.Fatalf("listLegTools after recovery: %v", err)
	}
	if !slices.Equal(got, []string{"read", "complete_leg"}) {
		t.Fatalf("listLegTools = %v, want [read complete_leg]", got)
	}
}
