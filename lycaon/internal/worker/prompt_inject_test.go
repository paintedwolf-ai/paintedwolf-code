package worker

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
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
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: "implement",
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader implement", err)
	return r
}

func TestWorkerAssignmentComposition(t *testing.T) {
	root := t.TempDir()
	renderer, reader := testInjectRenderer(t), testPreambleReader(t)
	for _, tc := range []struct {
		name      string
		scope     *api.TaskScope
		hasPrefix bool
	}{
		{"no scope", nil, false},
		{"unscoped read", &api.TaskScope{Mode: api.TaskScopeModeRead}, false},
		{"scoped read", &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"src/**"}}, true},
		{"write", &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"src/**"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compose := func(input string) string {
				t.Helper()
				got, err := taskbrief.BuildPrompt(t.Context(), renderer, reader, "session", root, nil, tc.scope, input)
				testutil.FailErr(t, "compose assignment", err)
				return got
			}
			prefix := compose("  ")
			if (strings.TrimSpace(prefix) != "") != tc.hasPrefix {
				t.Fatalf("unexpected scope projection %q", prefix)
			}
			assignment := t.Name() + "\n\n  " + t.TempDir()
			got := compose("\t" + assignment + "\n")
			before, ok := strings.CutSuffix(got, assignment)
			if !ok || strings.TrimSpace(before) != prefix || strings.Contains(before, assignment) {
				t.Fatalf("assignment %q must follow the unchanged scope exactly once, got %q", assignment, got)
			}
		})
	}
}
