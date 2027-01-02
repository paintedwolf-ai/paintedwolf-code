package workers

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A landing runs after its command ends. Reading a landed file in the same
// command line sees the pre-landing tree and says so alongside the landing
// notice; reading it in the next call sees the landed file without warning.
func TestLandingRunsAfterCommandAndSaysWhenSameCallReadsIt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initial      string
		landed       string
		hasInitial   bool
	}{
		{
			name:       "new file read in same call and next call",
			hasInitial: false,
			landed:     "<html><body>Ready</body></html>\n",
		},
		{
			name:       "updated file read in same call and next call",
			hasInitial: true,
			initial:    "<html><body>Placeholder</body></html>\n",
			landed:     "<html><body>Final</body></html>\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			wiring.CleanupBundledRuntime(t, filepath.Join(state, "config"))
			var h *wiring.Harness
			scripts := wiring.NewQueuedWorkerScripts()
			h = wiring.BuildForTestAt(t, state, wiring.WithLLMClient(scripts.Mock(&h)), wiring.WithoutCoordinatorLoop())
			f := workerFlowOn(t, h, "landing-order", func(dir string) {
				(&workerFlow{t: t, dir: dir}).seed("README.md", "site\n")
				if tc.hasInitial {
					(&workerFlow{t: t, dir: dir}).seed("site/index.html", tc.initial)
				}
				gittest.InitCommit(t, dir, "start")
			})
			f.scripts = scripts
			f.scripts.Push("implementer", writes("site/index.html", tc.landed), delivers("complete", "Wrote site/index.html."))
			f.start("builder", "implementer", "Write site/index.html.", "site/index.html")
			f.drain()
			result := f.result("builder", 1).ResultID

			sameCallCmd := fmt.Sprintf(`sqlite3 "$db/records.db" "INSERT INTO landings(overlay_id) VALUES ('%s')" && cat site/index.html`, result)
			sameCallOut := f.coordinatorCommand(sameCallCmd)
			if !strings.Contains(sameCallOut, "ran after this command ended") {
				t.Fatalf("same-call landing output lacks after-command notice:\n%s", sameCallOut)
			}
			if !strings.Contains(sameCallOut, "Read before the landing ran after this command ended") || !strings.Contains(sameCallOut, "site/index.html") {
				t.Fatalf("same-call landing output does not name site/index.html as read before landing:\n%s", sameCallOut)
			}
			f.wantChange("builder", result, workerrecords.ChangeLanded)
			f.wantPrimary("site/index.html", tc.landed)

			nextCallOut := f.coordinatorCommand("cat site/index.html")
			if !strings.Contains(nextCallOut, strings.TrimSpace(tc.landed)) {
				t.Fatalf("next-call read did not see landed file:\n%s", nextCallOut)
			}
			if strings.Contains(nextCallOut, "Read before the landing") {
				t.Fatalf("next-call read unexpectedly warned about landing:\n%s", nextCallOut)
			}
		})
	}
}

func (f *workerFlow) coordinatorCommand(cmd string) string {
	f.t.Helper()
	f.coordinatorCalls(api.ToolCall{ID: "cmd-" + f.t.Name(), Name: "command", Args: map[string]any{"command": cmd}})
	msgs := f.h.SessionMessages(f.t, f.session)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == api.MessageRoleTool && msgs[i].ToolResult != nil && msgs[i].ToolResult.Tool == "command" {
			return msgs[i].ToolResult.Content
		}
	}
	f.t.Fatalf("no command tool result found for %q", cmd)
	return ""
}
