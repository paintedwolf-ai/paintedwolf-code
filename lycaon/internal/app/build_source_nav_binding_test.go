package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWriteDeliveryDistinguishesBindingsFromNameMatches(t *testing.T) {
	for _, first := range []string{"write", "area"} {
		t.Run(first, func(t *testing.T) { checkBindingOrder(t, first, false) })
		t.Run("alias-only/"+first, func(t *testing.T) { checkBindingOrder(t, first, true) })
	}
}

type heldCallFile struct {
	workspaceManifestProvider
	entered, release chan struct{}
	once             sync.Once
	foreground       atomic.Bool
	mu               sync.Mutex
	reads            map[string]int
}

func (g *heldCallFile) SnapshotManifest(ctx context.Context, root, view string) (navcapture.CaptureManifest, bool) {
	m, ok := g.workspaceManifestProvider.SnapshotManifest(ctx, root, view)
	for i, file := range m.Files {
		m.Files[i].ReadBytes = func(ctx context.Context) ([]byte, error) {
			g.mu.Lock()
			g.reads[file.Path]++
			g.mu.Unlock()
			if file.Path == "calls.py" {
				// Never gate the caller that must release this reader.
				if guidance.AdvisoryDeliveryMetaFromContext(ctx).OccurrenceKey != "" {
					g.foreground.Store(true)
					return nil, context.Canceled
				}
				g.once.Do(func() { close(g.entered) })
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-g.release:
				}
			}
			return file.ReadBytes(ctx)
		}
		if file.Path == "calls.py" {
			// Hold the first background read, even if enumeration order
			// changes. The second foreground lookup must still see the
			// entire cold batch, never join a blocked single-file flight.
			m.Files[0], m.Files[i] = m.Files[i], m.Files[0]
		}
	}
	return m, ok
}

func (g *heldCallFile) assertReads(t *testing.T, files, passes int) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.reads) != files {
		t.Fatalf("read %d paths, expected %d", len(g.reads), files)
	}
	for path, n := range g.reads {
		if n != passes || !strings.HasSuffix(path, ".py") {
			t.Fatalf("unexpected read work %s=%d, wanted %d reads per eligible file", path, n, passes)
		}
	}
}

func checkBindingOrder(t *testing.T, first string, aliasOnly bool) {
	f, proj, root, _, sess, pf, getLast := setupEndToEndSourceNavFixture(t)
	dataDir := t.TempDir()
	views := outputviews.New(f.Database, dataDir, 0)

	const before = "def helper(): return 0\n"
	const after = "def helper(): return 1\n"
	testutil.FailErr(t, "create package", os.Mkdir(filepath.Join(root.Path, "sample"), 0700))
	for name, src := range map[string]string{
		"sample/__init__.py": "pass\n",
		"sample/a.py":        after,
		"b.py":               "def helper(): return 2\n",
		"calls.py":           "from sample.a import helper as h\ndef run():\n    return h()\n",
		"other.py":           "from b import helper\ndef run():\n    return helper()\n",
	} {
		if name == "other.py" && aliasOnly {
			src = "def run(): return None\n"
		}
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root.Path, name), []byte(src), 0600))
	}
	// Keep cold selection beyond the foreground parse cap in both
	// projections, including when the area excludes the entire package.
	// The held file must be reached by the background subscriber.
	const extra = sourcenav.DefaultForegroundMaxParseFiles + 1
	for i := range extra {
		path := filepath.Join(root.Path, fmt.Sprintf("support_%d.py", i))
		testutil.FailErr(t, "write support", os.WriteFile(path, []byte("pass\n"), 0600))
	}
	const files = 5 + extra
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
	gate := &heldCallFile{reads: make(map[string]int), workspaceManifestProvider: provider, entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	svc := functionalNavigation(t, cat.Captures, gate, publisher)
	t.Cleanup(func() { svc.ClearSession(sess.ID) })
	pf.SetSourceNav(svc)
	_, err := cat.Snapshot(t.Context(), proj.ID, []sourcecatalog.Root{{ID: root.ID, Path: root.Path}})
	testutil.FailErr(t, "warm inventory", err)
	_ = repomap.TagsFromBytes(t.Context(), "warm.py", []byte(before))
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID}, Host: tools.InvocationHost{SessionOutputDir: f.OutputDir, SessionOutputViews: views}}
	var delayed sourcenav.PendingNote
	deliver := func(occurrence string) string {
		ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
			SessionID: sess.ID, ProjectID: proj.ID, CallerID: sess.ID, TurnID: occurrence, OccurrenceKey: occurrence, SessionOutputDir: f.OutputDir,
			Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
		})
		ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
		source := after
		if occurrence == "normalized" {
			source = strings.ReplaceAll(after, "\n", "\r\n")
		}
		facts := guidance.ToolResultFacts{SourceNav: guidance.SourceNavObservation{InvocationID: occurrence, Writes: []guidance.SourceNavCommittedWrite{{
			RootID: root.ID, ViewID: "primary", Path: "sample/a.py", BeforeRevision: "a0", AfterRevision: "a1", BeforeBytes: []byte(before), AfterBytes: []byte(source),
		}}}}
		if occurrence == "delayed" {
			var ok bool
			delayed, ok = svc.Prepare(ctx, sourcenav.EvaluateInput{SessionID: sess.ID, ProjectID: proj.ID, CallerID: sess.ID, TurnID: occurrence, SessionOutputDir: f.OutputDir, Observation: facts.SourceNav})
			if !ok || delayed.Note.Pointer == "" || delayed.Note.CoverageComplete {
				t.Fatalf("expected staged partial: %+v", delayed.Note)
			}
			return delayed.Note.Pointer
		}
		command, raw, policy := "cat update > sample/a.py", `{"status":0}`, sourcenav.PolicyWriteCalls
		if occurrence == "area" {
			command, policy = "cat sample/a.py", sourcenav.PolicyAreaContext
			result, err := f.Call(t, ctx, command)
			testutil.FailErr(t, "read declaration", err)
			raw, facts = result, getLast().Facts
			facts.SourceNav.AreaReads = append(facts.SourceNav.AreaReads, facts.SourceNav.AreaReads...)
		}
		out, delivered := pf.AfterTool(ctx, sess, "command", map[string]any{"command": command}, raw, 1, facts)
		if gate.foreground.Load() {
			t.Fatalf("%s read the held caller synchronously", occurrence)
		}
		pointer := reachPointerPattern.FindString(out)
		if pointer == "" || !delivered.RenderedCode(policy) {
			t.Fatalf("%s missing pointer: %+v %q", occurrence, delivered.Codes, out)
		}
		return pointer
	}
	pointer := deliver(first)
	select {
	case <-gate.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("missing caller capture")
	}
	second := "area"
	if first == "area" {
		second = "write"
	}
	other := deliver(second)
	staged := deliver("delayed")
	// Settle queues the follower asynchronously. Keep the first build open
	// until both consumers have attached to the same snapshot.
	testutil.WaitFor(t, "attach both delivery subscribers", func() bool {
		stats := cat.Captures.Stats()
		return stats.BackgroundJoins > 0 || stats.BackgroundBuilds > 1
	})
	release()
	for _, ptr := range []string{pointer, other} {
		assertBindingGeneration(t, waitBoundSelector(t, tc, ptr), aliasOnly)
	}
	testutil.WaitFor(t, "shared build to release", func() bool { return cat.Captures.Stats().ActiveBuildBytes == 0 })
	if staged == pointer || staged == other {
		t.Fatalf("staged occurrence reused an in-flight generation %q", staged)
	}
	svc.Settle(delayed, true, true)
	assertBindingGeneration(t, waitBoundSelector(t, tc, staged), aliasOnly)
	gate.assertReads(t, files, 1)
	assertBindingGeneration(t, waitBoundSelector(t, tc, deliver("warm")), aliasOnly)
	if first == "write" && !aliasOnly {
		body := waitBoundSelector(t, tc, deliver("normalized"))
		if strings.Contains(body, "resolved:") || !strings.Contains(body, "reason=unknown_target") {
			t.Fatalf("different file encoding cannot prove graph edges: %s", body)
		}
	}
	gate.assertReads(t, files, 1)
	if stats := cat.Captures.Stats(); stats.Parses != files || stats.BackgroundBuilds != 1 || stats.BackgroundJoins != 1 {
		t.Fatalf("repeated caller capture: %+v", stats)
	}
	if aliasOnly {
		// Clear the detached graph and its owned projections while preserving
		// ordinary same-name captures. The host must offer a pointer for a fresh
		// authorized occurrence even though its spelling lookup returns zero.
		cat.Captures.ClearBindings(sess.ID)
		assertBindingGeneration(t, waitBoundSelector(t, tc, deliver("recover")), true)
		gate.assertReads(t, files, 2)
		if st := cat.Captures.Stats(); st.BackgroundBuilds != 2 || st.Parses != 2*files {
			t.Fatalf("unexpected rebind work %+v", st)
		}
	}
	revoked.Store(true)
	if _, err := projectpaths.ResolveRead(t.Context(), nil, tc, pointer); err == nil {
		t.Fatal("revoked binding remained readable")
	}
}

func assertBindingGeneration(t *testing.T, body string, aliasOnly bool) {
	t.Helper()
	if strings.Count(body, "resolved: calls.py:3:12 ") != 1 || strings.Contains(body, "resolved: other.py:") || strings.Contains(body, "other.py:3 helper") == aliasOnly || !strings.Contains(body, "criterion: same_name_call_sites") {
		t.Fatalf("mixed graph edges and same-name witnesses: %s", body)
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
