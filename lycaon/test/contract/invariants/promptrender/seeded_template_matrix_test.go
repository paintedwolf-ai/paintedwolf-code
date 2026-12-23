//go:build !race

package promptrender_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"

	"github.com/lycaon/lycaon/internal/protectedpath"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

const seededKick = "coordinator-roots-changed"

// On the coordinator kick row, a guidance template, served through the
// checkout's prompt overlay, that names a tool no coordinator surface offers
// invariantstest.Fails on every surface; the stock template and a rewording of it that keeps
// its names pass.
func TestPromptRenderReachFailsOnASeededTemplate(t *testing.T) {
	t.Parallel()
	kicks := invariantstest.Rule(t, promptrender.Family, "coordinator-kicks-name-only-offered-tools")
	stockKick, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), guidanceDir+seededKick+".md"))
	contractcheck.FailErr(t, "read the stock kick", err)
	overlay := "lycaon/" + protectedpath.PromptFilesDirName + "/kicks/" + seededKick + ".md"
	anchors := map[string]string{
		"lycaon/internal/prompts/render.go": "package prompts\n\ntype FileTemplateEngine struct{}\n\nfunc (e *FileTemplateEngine) RenderKick() {}\n",
	}
	reworded := "To keep you oriented: " + strings.ReplaceAll(string(stockKick), "\n\n", "\n\nIn addition: ")
	seeded := string(stockKick) + "\nTo settle this, call `complete_leg`.\n"
	// No tool schema has wait_ms, so the argument is stale wherever it is
	// attributed.
	staleArg := string(stockKick) + "\nAsk again with `ask_user(prompt=…, wait_ms=500)`.\n"
	ownArg := string(stockKick) + "{% if profile_has_ask_user %}\nAsk again with `ask_user(prompt=…)`.\n{% endif %}"
	for name, tc := range map[string]struct {
		overlay string
		want    invariantstest.Outcome
		names   []string
	}{
		"stock template":  {want: invariantstest.Passes},
		"reworded":        {overlay: reworded, want: invariantstest.Passes},
		"seeded tool":     {overlay: seeded, want: invariantstest.Violates, names: []string{"complete_leg"}},
		"seeded argument": {overlay: staleArg, want: invariantstest.Violates, names: []string{"wait_ms", "ask_user"}},
		"own argument":    {overlay: ownArg, want: invariantstest.Passes},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := invariantstest.With(anchors, map[string]string{overlay: tc.overlay})
			res := invariants.Evaluate(invariantstest.Fixture(t, files), kicks)
			invariantstest.Expect(t, res, tc.want, 0)
			for _, v := range res.Violations {
				if !strings.Contains(v.Message, "kick "+seededKick+" ") || !slices.ContainsFunc(tc.names, func(n string) bool { return strings.Contains(v.Message, n) }) {
					t.Errorf("violation outside the seeded template and %v: %s", tc.names, v)
				}
			}
			if len(tc.names) > 0 && !slices.ContainsFunc(res.Violations, func(v invariants.Finding) bool { return strings.Contains(v.Message, tc.names[0]) }) {
				t.Errorf("no violation reports %s", tc.names[0])
			}
		})
	}
}
