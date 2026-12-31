package assembly

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The prompts that ship show the folders of the project on each turn. A template
// of the project can leave them out, whether it replaces the prompt or the part
// that lists them.
func TestListsFolders(t *testing.T) {
	overlay := func(ref, text string) string {
		dir := t.TempDir()
		path := filepath.Join(prompts.ProjectPromptFilesDir(dir), filepath.FromSlash(ref))
		testutil.FailErr(t, "create the template folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write the template", os.WriteFile(path, []byte(text), 0o600))
		return dir
	}
	for name, tc := range map[string]struct {
		project string
		want    bool
	}{
		"shipped":                  {"", true},
		"own prompt":               {overlay("agents/coordinator-core.md", "Be brief."), false},
		"own prompt, listing":      {overlay("agents/coordinator-core.md", "{% for r in workspace_roots %}{{ r.variable }} {% endfor %}"), true},
		"own prompt, one folder":   {overlay("agents/coordinator-core.md", "Work in {{ workspace_roots.0.variable }}."), true},
		"own prompt, shipped part": {overlay("agents/coordinator-core.md", "Be brief.\n{% include \"partials/workspace-roots.md\" %}"), true},
		"own part":                 {overlay("partials/workspace-roots.md", "Ask for the folders."), false},
	} {
		t.Run(name, func(t *testing.T) {
			engine := archiveTestEngine(t)
			deps := engine.deps()
			deps.ProjectOverlayRootPaths = func(context.Context, *api.Session) ([]string, error) {
				if tc.project == "" {
					return nil, nil
				}
				return []string{tc.project}, nil
			}
			engine.SetDeps(deps)
			for _, agent := range []string{"", "coordinator"} {
				got, err := engine.ListsFolders(t.Context(), &api.Session{ID: "chat", AgentType: agent})
				testutil.FailErr(t, "read the prompt", err)
				if got != tc.want {
					t.Fatalf("agent %q lists folders = %v; want %v", agent, got, tc.want)
				}
			}
		})
	}
}
