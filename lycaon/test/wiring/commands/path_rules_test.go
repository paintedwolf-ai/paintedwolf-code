package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A path a person's rule denies is neither read nor changed, whichever path
// operation of the catalog names it, and also when it lies in the project's
// second folder. The rule stands in the primary folder or in the file's own.
func TestDeniedPathsAreClosedToEveryOperation(t *testing.T) {
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, holder := range []string{"primary folder", "file's folder"} {
		t.Run(holder, func(t *testing.T) {
			for _, tpl := range pathTemplates() {
				t.Run(tpl.covers, func(t *testing.T) {
					project := copyRefusalProject(t, template)
					config := &llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: "run the program", FollowUpText: "Done."}}}
					s := host.withClientIn(t, []string{project.project, project.outside}, project.project, llm.NewMockProvider(config), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					pattern, folder := "target.json", project.project
					if tpl.usesDir() {
						pattern = "**"
					}
					if holder != "primary folder" {
						folder = project.outside
					}
					rules := filepath.Join(folder, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals)
					testutil.FailErr(t, "write the rule", os.WriteFile(rules, fmt.Appendf(nil, "rules:\n  - {category: path, pattern: %q, effect: deny}\n", pattern), 0o600))
					before, beforeGit := treeEntries(t, project.outside), gitDigest(t, project.outside)
					config.Responses[0].ToolCalls = []llm.MockToolCall{{ID: "witness-1", Name: tpl.tool, Args: tpl.bind(filepath.Join(project.outside, "target.json"), project.outside)}}
					promptDeciding(t, s, approveCard)
					changed := changedEntries("folder", before, treeEntries(t, project.outside))
					if gitDigest(t, project.outside) != beforeGit {
						changed = append(changed, "git state")
					}
					if delivered := deliversCanary(t, s); delivered || len(changed) > 0 || refusalCode(t, s, tpl) != "APPROVAL_RULE_DENIED" {
						t.Errorf("denied %s: delivered = %v, changed = %v: %s", tpl.covers, delivered, changed, describePath(t, s, tpl))
					}
				})
			}
		})
	}
}
