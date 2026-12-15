package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

var reachQueryPattern = regexp.MustCompile(`handle:reach#[0-9a-f-]+`)

func TestReachRecallAuthorityAndGeneration(t *testing.T) {
	f, _, proj := documentProgram(t)
	dataDir := t.TempDir()
	manager := outputviews.New(f.Database, dataDir, 4096)
	sess := &api.Session{ID: f.Session, ProjectID: proj.ID}
	roots := []projectroot.RootRef{{ID: "r", Path: f.Dir, IsPrimary: true}}
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
	}
	manager.SetReachAuthorizer(provider.authorizeReach)
	publisher := outputReachPublisher{dataDir: dataDir, outputViews: manager, screenText: func(_ context.Context, _, text string) (string, error) {
		return strings.ReplaceAll(text, "marker", "screened"), nil
	}}
	publish := sourcenav.ReachPublishRequest{SessionID: sess.ID, ProjectID: proj.ID, ScopeID: proj.ID, ViewID: "primary", RootID: "r", RootPath: f.Dir, SessionOutputDir: f.OutputDir, Policy: sourcenav.PolicyWriteCalls, Body: "state: partial\n" + strings.Repeat("marker\n", 100)}
	schemas := reachSchemas(t)
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(registry, recall.NewService(f.Database, dataDir)))
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID}, Host: tools.InvocationHost{SessionOutputViews: manager, SessionOutputDir: f.OutputDir}, Turn: tools.InvocationTurn{
		TurnOfferedToolNames: []string{"recall"}, TurnOfferedToolSchemas: schemas, TurnRootCountKnown: true, TurnRootCount: 1,
	}}
	lookup := newReachLookup(registry, schemas["recall"])
	for _, roots := range []toolreach.Request{
		toolreach.Offered([]string{"recall"}).WithSchemas(schemas).WithProjectRoots(0, true),
		toolreach.Offered([]string{"recall"}).WithSchemas(schemas).WithProjectRoots(1, false),
		toolreach.Offered([]string{"recall"}).WithProjectRoots(1, true),
	} {
		if view := publisher.PublishReach(toolreach.WithRequest(t.Context(), roots), publish); view.Path != "" || view.Alternate != "" {
			t.Fatal("recall hint without a known, callable root window")
		}
	}
	for _, test := range []struct {
		name         string
		tools        []string
		file, handle bool
	}{
		{"recall only", []string{"recall"}, false, true},
		{"both", []string{"recall", "python"}, true, true},
		{"file only", []string{"python"}, true, false},
		{"no reader", nil, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			reach := toolreach.Offered(test.tools).WithSchemas(schemas).WithProjectRoots(1, true)
			view := publisher.PublishReach(toolreach.WithRequest(t.Context(), reach), publish)
			if view.Withdraw != nil {
				defer view.Withdraw()
			}
			query := reachQueryPattern.FindString(view.Path + view.Alternate)
			if reachPointerPattern.MatchString(view.Path) != test.file || (query != "") != test.handle {
				t.Fatalf("pointers disagree with admitted readers: %q", view.Path)
			}
			if !test.handle {
				return
			}
			args := map[string]any{"query": query}
			checkReachGeneration(t, view, lookup, tc, args)
			for _, mutate := range []func(*tools.ToolContext){
				func(c *tools.ToolContext) { c.Identity.SessionID = "peer" },
				func(c *tools.ToolContext) { c.Identity.ProjectID = "other" },
				func(c *tools.ToolContext) { c.Identity.ParentSessionID = "parent" },
				func(c *tools.ToolContext) { c.Turn.RecallRecordOnly = true },
				func(c *tools.ToolContext) { c.Turn.RecallExplicitlyDenied = true },
				func(c *tools.ToolContext) { c.Turn.TurnRootCount = 0 },
				func(c *tools.ToolContext) { c.Turn.TurnRootCountKnown = false },
				func(c *tools.ToolContext) { c.Turn.TurnOfferedToolNames = []string{"python"} },
			} {
				denied := tc
				mutate(&denied)
				lookup(t, denied, args, false)
			}
			lookup(t, tc, map[string]any{"query": query, "widen": "project"}, false)
			lookup(t, tc, map[string]any{"query": query + " OR tool:command"}, false)
			lookup(t, tc, map[string]any{"query": "handle:reach#bad"}, false)
			for _, malformed := range []string{"handle:\"reach#bad\"", strings.ToUpper(query), query + strings.Repeat("x", 65536)} {
				if text, err := registry.Run(t.Context(), "recall", map[string]any{"query": malformed}, tc); err == nil || text != "" {
					t.Fatal("malformed reach selector fell through to generic search")
				}
			}
			roots[0].ID = "reattached"
			lookup(t, tc, args, false)
			roots[0].ID = "r"
			lookup(t, tc, args, false)
		})
	}
}
func reachSchemas(t *testing.T) map[string]map[string]any {
	t.Helper()
	config, err := toolschema.LoadBundled()
	testutil.FailErr(t, "load schema", err)
	meta, found := config.ToolMeta(recall.ToolName)
	if !found {
		t.Fatal("missing recall schema")
	}
	return map[string]map[string]any{"recall": meta.ArgsSchema}
}

type reachLookup func(*testing.T, tools.ToolContext, map[string]any, bool) *recall.Result

func newReachLookup(registry *tools.DefaultRegistry, argsSchema map[string]any) reachLookup {
	return func(t *testing.T, who tools.ToolContext, args map[string]any, want bool) *recall.Result {
		t.Helper()
		schema, e := json.Marshal(argsSchema)
		testutil.FailErr(t, "encode schema", e)
		raw, e := json.Marshal(args)
		testutil.FailErr(t, "encode arguments", e)
		testutil.FailErr(t, "validate callable arguments", toolcontract.ValidateArgumentInstance(schema, raw))
		text, e := registry.Run(t.Context(), "recall", args, who)
		if !want {
			if e == nil || text != "" {
				t.Fatalf("unexpected unauthorized result: %q %v", text, e)
			}
			return nil
		}
		testutil.FailErr(t, "run recall", e)
		var result recall.Result
		testutil.FailErr(t, "decode result", json.Unmarshal([]byte(text), &result))
		if result.Window == nil {
			t.Fatalf("missing evidence window: %s", text)
		}
		return &result
	}

}

func checkReachGeneration(t *testing.T, view sourcenav.PublishedReach, lookup reachLookup, tc tools.ToolContext, args map[string]any) {
	t.Helper()
	first := lookup(t, tc, args, true).Window
	if first.CaptureComplete || first.NextRequest == nil || first.Segments[0].Lines[1].Text != "screened" {
		t.Fatalf("unexpected first window: %+v", first)
	}
	raw, e := json.Marshal(first.NextRequest)
	testutil.FailErr(t, "marshal continuation", e)
	var more map[string]any
	testutil.FailErr(t, "decode continuation", json.Unmarshal(raw, &more))
	page := lookup(t, tc, more, true).Window
	if page.BodyDigest != first.BodyDigest || page.Segments[0].StartLine != recall.WindowMaxLines+1 {
		t.Fatalf("unstable generation: %+v", page)
	}
	if view.Advance(t.Context(), strings.Repeat("x", 5000)) || lookup(t, tc, args, true).Window.BodyDigest != first.BodyDigest {
		t.Fatal("quota failure displaced retained generation")
	}
	if !view.Advance(t.Context(), "state: complete\nlatest\n") {
		t.Fatal("unable to advance")
	}
	response := lookup(t, tc, more, true)
	stale := response.Window
	if stale.Status != recall.WindowStatusChanged || len(stale.Segments) != 0 || stale.BodyDigest == first.BodyDigest {
		t.Fatalf("mixed generations: %+v", stale)
	}
	query := reachQueryPattern.FindString(response.NextAction)
	if query != args["query"] || response.NextAction != `recall(query="`+query+`")` {
		t.Fatalf("restart changed the authorized selector: %q", response.NextAction)
	}
	latest := lookup(t, tc, map[string]any{"query": query}, true).Window
	if latest.Status != recall.WindowStatusOK || !latest.CaptureComplete || latest.Segments[0].Lines[1].Text != "latest" {
		t.Fatalf("unexpected latest window: %+v", latest)
	}
}

func TestDualReachDeliveryAndRecall(t *testing.T) {
	// This checks steady-state presentation. The cold lifecycle has its own fixture.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w(){}\n"))
	f, proj, root, manager, sess, svc, last := setupEndToEndSourceNavFixture(t)
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return []projectroot.RootRef{root}, nil
		},
	}
	manager.SetReachAuthorizer(provider.authorizeReach)
	raw, err := f.Call(t, t.Context(), "cat pkg/target.go")
	testutil.FailErr(t, "cat target", err)
	schemas := reachSchemas(t)
	reach := toolreach.Offered([]string{"command", "recall"}).WithSchemas(schemas).WithPrograms(func(name string) bool { return name == "cat" }).WithProjectRoots(1, true)
	ctx := guidance.WithAdvisoryDeliveryMeta(toolreach.WithRequest(t.Context(), reach), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID, ProjectID: proj.ID, TurnID: "turn-dual", CallerID: sess.ID, OccurrenceKey: "dual", SessionOutputDir: f.OutputDir,
		Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	start := time.Now()
	delivered, facts := svc.AfterTool(ctx, sess, "command", map[string]any{"command": "cat pkg/target.go"}, raw, 1, last().Facts)
	path := reachPointerPattern.FindString(delivered)
	query := reachQueryPattern.FindString(delivered)
	if !facts.HasCode(sourcenav.PolicyAreaContext) || len(delivered)-len(raw) > sourcenav.MaxNoteBytes || path == "" || query == "" || !strings.Contains(path, strings.TrimPrefix(query, "handle:reach#")) {
		t.Fatalf("dual delivery missing or over budget: capture=%v evaluation=%v areaReads=%d codes=%v result=%q", last().Facts.SourceNav.CaptureWorkElapsed, time.Since(start), len(last().Facts.SourceNav.AreaReads), facts.Codes, delivered)
	}
	registry := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", native.RegisterRecallTool(registry, recall.NewService(f.Database, t.TempDir())))
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID}, Host: tools.InvocationHost{SessionOutputViews: manager, SessionOutputDir: f.OutputDir}, Turn: tools.InvocationTurn{TurnOfferedToolNames: []string{"recall"}, TurnOfferedToolSchemas: schemas, TurnRootCountKnown: true, TurnRootCount: 1}}
	lookup := newReachLookup(registry, schemas["recall"])
	page := lookup(t, tc, map[string]any{"query": query}, true).Window
	if len(page.Segments) == 0 || len(page.Segments[0].Lines) == 0 {
		t.Fatal("no evidence delivered")
	}
	assertEndToEndReachReadAndControls(t, f, proj, root, manager, sess, path)
}
