package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWriteDeliveryDistinguishesBindingsFromNameMatches(t *testing.T) {
	f, proj, _, _, sess, pf, _ := setupEndToEndSourceNavFixture(t)
	dataDir := t.TempDir()
	views := outputviews.New(f.Database, dataDir, 0)
	root := projectroot.RootRef{ID: "authorized", Path: t.TempDir(), IsPrimary: true}
	const before = "def helper(): return 0\n"
	const after = "def helper(): return 1\n"
	for name, src := range map[string]string{
		"a.py":     after,
		"b.py":     "def helper(): return 2\n",
		"calls.py": "from a import helper as h\ndef run():\n    return h()\n",
		"other.py": "from b import helper\ndef run():\n    return helper()\n",
	} {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root.Path, name), []byte(src), 0600))
	}
	var revoked atomic.Bool
	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			if revoked.Load() {
				return nil, nil
			}
			return []projectroot.RootRef{root}, nil
		},
		currentSnapshot: cat.Current,
	}
	views.SetReachAuthorizer(provider.authorizeReach)
	publisher := outputReachPublisher{dataDir: dataDir, outputViews: views, screenText: func(_ context.Context, _, s string) (string, error) { return s, nil }}
	svc := sourcenav.NewService(cat.Captures, provider, publisher)
	t.Cleanup(func() { svc.ClearSession(sess.ID) })
	pf.SetSourceNav(svc)
	_, err := cat.Snapshot(t.Context(), proj.ID, []sourcecatalog.Root{{ID: root.ID, Path: root.Path}})
	testutil.FailErr(t, "warm inventory", err)
	_ = repomap.TagsFromBytes(t.Context(), "warm.py", []byte(before))
	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID, ProjectID: proj.ID, CallerID: sess.ID, TurnID: "binding", OccurrenceKey: "binding", SessionOutputDir: f.OutputDir,
		Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
	facts := guidance.ToolResultFacts{SourceNav: guidance.SourceNavObservation{InvocationID: "binding", Writes: []guidance.SourceNavCommittedWrite{{
		RootID: root.ID, ViewID: "primary", Path: "a.py", BeforeRevision: "a0", AfterRevision: "a1", BeforeBytes: []byte(before), AfterBytes: []byte(after),
	}}}}
	out, delivered := pf.AfterTool(ctx, sess, "command", map[string]any{"command": "cat update > a.py"}, `{"status":0}`, 1, facts)
	pointer := reachPointerPattern.FindString(out)
	if pointer == "" || !delivered.RenderedCode(sourcenav.PolicyWriteCalls) {
		t.Fatalf("write occurrence missing pointer: %+v %q", delivered.Codes, out)
	}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID}, Host: tools.InvocationHost{SessionOutputDir: f.OutputDir, SessionOutputViews: views}}
	body := waitBoundSelector(t, tc, pointer)
	if !strings.Contains(body, "resolved: calls.py:3:12 ") || strings.Contains(body, "resolved: other.py:") || !strings.Contains(body, "other.py:3 helper") || !strings.Contains(body, "criterion: same_name_call_sites") {
		t.Fatalf("mixed graph edges and same-name witnesses: %s", body)
	}
	if stats := cat.Captures.Stats(); stats.Parses != 4 || stats.BackgroundBuilds != 1 {
		t.Fatalf("repeated caller capture: %+v", stats)
	}
	revoked.Store(true)
	if _, err := projectpaths.ResolveRead(t.Context(), nil, tc, pointer); err == nil {
		t.Fatal("revoked binding remained readable")
	}
}

func waitBoundSelector(t *testing.T, tc tools.ToolContext, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	var body string
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("no bound generation: %s", body)
		case <-tick.C:
			resolved, err := projectpaths.ResolveRead(ctx, nil, tc, path)
			testutil.FailErr(t, "resolve selector", err)
			raw, err := resolved.ReadBounded(1 << 20)
			testutil.FailErr(t, "read selector", err)
			body = string(raw)
			if strings.HasPrefix(body, "state: complete\n") {
				return body
			}
		}
	}
}
