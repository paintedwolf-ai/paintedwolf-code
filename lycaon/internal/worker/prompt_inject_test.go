package worker

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func testInjectRenderer(t *testing.T) *prompts.InjectRenderer {
	t.Helper()
	return promptstest.InjectRenderer(t)
}

func testPreambleReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	r, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader implement", err)
	return r
}

func TestWorkerAssignmentComposition(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scope      *api.TaskScope
		assignment string
	}{
		{"no scope", nil, "  inspect files  "},
		{"unscoped read", &api.TaskScope{Mode: api.TaskScopeModeRead}, "inspect files"},
		{"write", &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}}, "  update files  "},
		{"scope alone", &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}}, "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			renderer, reader := testInjectRenderer(t), testPreambleReader(t)
			got, err := BuildWorkerPrompt(t.Context(), renderer, reader, "session", root, nil, tc.scope, tc.assignment)
			testutil.FailErr(t, "compose assignment", err)
			assignment := strings.TrimSpace(tc.assignment)
			if tc.scope == nil || tc.scope.Mode == api.TaskScopeModeRead {
				if got != assignment {
					t.Fatalf("empty scope changed assignment: %q", got)
				}
				return
			}
			preamble, err := RenderWorkerTaskPreamble(t.Context(), renderer, reader, "session", root, nil, tc.scope)
			testutil.FailErr(t, "render scope", err)
			if strings.TrimSpace(preamble) == "" || got != strings.TrimSpace(strings.TrimSpace(preamble)+"\n\n"+assignment) {
				t.Fatalf("scope and assignment were not composed in order: %q", got)
			}
		})
	}
}
