//go:build !race

package promptrender

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/protectedpath"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

const seededKick = "coordinator-roots-changed"

// On the coordinator kick row, a guidance template, served through the
// checkout's prompt overlay, that names a tool no coordinator surface offers
// fails on every surface; the stock template and a rewording of it that keeps
// its names pass.
func TestPromptRenderReachFailsOnASeededTemplate(t *testing.T) {
	t.Parallel()
	const guidanceDir = "lycaon/config/packs/painted-wolf/platform/guidance/"
	stockKick, err := os.ReadFile(filepath.Join(contractcheck.RepoRoot(t), guidanceDir+seededKick+".md"))
	contractcheck.FailErr(t, "read the stock kick", err)
	overlay := "lycaon/" + protectedpath.PromptFilesDirName + "/kicks/" + seededKick + ".md"
	reworded := "To keep you oriented: " + strings.ReplaceAll(string(stockKick), "\n\n", "\n\nIn addition: ")
	seeded := string(stockKick) + "\nTo settle this, call `complete_leg`.\n"
	// No tool schema has wait_ms, so the argument is stale wherever it is
	// attributed.
	staleArg := string(stockKick) + "\nAsk again with `web_search(query=…, wait_ms=500)`.\n"
	ownArg := string(stockKick) + "{% if profile_has_web_search %}\nAsk again with `web_search(query=…)`.\n{% endif %}"
	recipients := holdCoordinatorRecipients(t)
	for name, tc := range map[string]struct {
		overlay string
		want    invariantstest.Outcome
		names   []string
	}{
		"stock template":  {want: invariantstest.Passes},
		"reworded":        {overlay: reworded, want: invariantstest.Passes},
		"seeded tool":     {overlay: seeded, want: invariantstest.Violates, names: []string{"complete_leg"}},
		"seeded argument": {overlay: staleArg, want: invariantstest.Violates, names: []string{"wait_ms", "web_search"}},
		"own argument":    {overlay: ownArg, want: invariantstest.Passes},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			corpus := invariantstest.Fixture(t, invariantstest.With(nil, map[string]string{overlay: tc.overlay}))
			defer corpus.Close()
			stock, err := LoadStock(t.Context())
			requireRender(t, err)
			stock.Site = corpus.Path("lycaon/" + protectedpath.PromptFilesDirName)
			var violations []string
			checkCoordinatorKicks(t, stock, recipients, func(v string) { violations = append(violations, v) })
			if (len(violations) > 0) != (tc.want == invariantstest.Violates) {
				t.Fatalf("unexpected violations: %v", violations)
			}
			for _, v := range violations {
				if !strings.Contains(v, "kick "+seededKick+" ") || !slices.ContainsFunc(tc.names, func(n string) bool { return strings.Contains(v, n) }) {
					t.Errorf("violation outside the seeded template and %v: %s", tc.names, v)
				}
			}
			if len(tc.names) > 0 && !slices.ContainsFunc(violations, func(v string) bool { return strings.Contains(v, tc.names[0]) }) {
				t.Errorf("no violation reports %s", tc.names[0])
			}
		})
	}
}
