package survey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"

	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func testSummarizeTool(t *testing.T, dir string) *SummarizeTool {
	t.Helper()
	caps := summarize.DefaultCaps()
	caps.Gather.IndexWaitMs = 30_000
	return &SummarizeTool{
		Boundary: nativefixture.Boundary(t),
		Caps:     caps,
	}
}

// briefingJSON is the briefing as its caller receives it.
func briefingJSON(ctx context.Context, tool *SummarizeTool, in SummarizeRequest, tctx tools.ToolContext) (string, error) {
	resp, _, err := tool.Summarize(ctx, in, tctx)
	if err != nil {
		return "", err
	}
	raw, err := literaljson.Marshal(resp)
	return string(raw), err
}

func decodeSummarizeResponse(t *testing.T, raw string) SummarizeResponse {
	t.Helper()
	var resp SummarizeResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("decode summarize response: %v", err)
	}
	return resp
}

func assertSummarizeReject(t *testing.T, err error, wantCode string) {
	t.Helper()
	var reject *toolrejection.ToolReject
	if err == nil || !errors.As(err, &reject) || reject.Code.String() != wantCode {
		t.Fatalf("err = %v, want reject code %q", err, wantCode)
	}
}

func TestSummarizeToolRejectCodes(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "pkg/a.go", "package main\n")
	tool := testSummarizeTool(t, dir)
	ctx := context.Background()
	tctx := nativefixture.Context(dir)

	cases := []struct {
		name string
		args SummarizeRequest
		code string
	}{
		{"no input at all", SummarizeRequest{}, "SUMMARIZE_NO_INPUT"},
		{"task only, no material", SummarizeRequest{Task: "explain"}, "SUMMARIZE_NO_INPUT"},
		{"pattern needs path", SummarizeRequest{Task: "explain", Pattern: "func Main"}, "SUMMARIZE_PATTERN_NEEDS_PATH"},
		{"content too large", SummarizeRequest{
			Task:    "explain",
			Content: strings.Repeat("x", summarize.DefaultCaps().Gather.InlineMaxBytes+1),
		}, "SUMMARIZE_CONTENT_TOO_LARGE"},
		{"empty paths", SummarizeRequest{Task: "explain", Paths: []string{}}, "SUMMARIZE_NO_INPUT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := briefingJSON(ctx, tool, tc.args, tctx)
			assertSummarizeReject(t, err, tc.code)
		})
	}

	t.Run("content below floor returns verbatim", func(t *testing.T) {
		const tiny = "tiny paste"
		raw, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "explain", Content: tiny}, tctx)
		testutil.FailErr(t, "run", err)
		resp := decodeSummarizeResponse(t, raw)
		if len(resp.Pack.Substance) != 1 || resp.Pack.Substance[0].Body != tiny {
			t.Fatalf("pack substance = %+v, want verbatim [%q]", resp.Pack.Substance, tiny)
		}
		if !resp.Coverage.Complete {
			t.Fatalf("coverage = %+v", resp.Coverage)
		}
		if resp.Gather.Mode != string(summarize.ModeInline) || resp.Gather.Bytes != len(tiny) {
			t.Fatalf("gather = %+v", resp.Gather)
		}
	})

	t.Run("content below floor parseable go runs structure", func(t *testing.T) {
		const snippet = "package main\n\nfunc Hello() string { return \"hi\" }\n"
		if len(snippet) >= summarize.DefaultCaps().Gather.InlineMinBytes {
			t.Fatalf("snippet too large for floor test: %d", len(snippet))
		}
		raw, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "what does this export", Content: snippet}, tctx)
		testutil.FailErr(t, "run", err)
		resp := decodeSummarizeResponse(t, raw)
		// Structure ran (not verbatim passthrough): skeleton carries the symbol.
		if len(resp.Pack.Skeleton) == 0 {
			t.Fatalf("expected structure pack skeleton for parseable snippet, got %+v", resp.Pack)
		}
	})

	t.Run("single path missing rejects structured", func(t *testing.T) {
		_, err := briefingJSON(ctx, tool, SummarizeRequest{Path: "no/such/file.go"}, tctx)
		assertSummarizeReject(t, err, "SUMMARIZE_PATHS_MISSING")
	})

	t.Run("path without task runs", func(t *testing.T) {
		if _, err := briefingJSON(ctx, tool, SummarizeRequest{Path: "pkg/a.go"}, tctx); err != nil {
			var reject *toolrejection.ToolReject
			if errors.As(err, &reject) {
				t.Fatalf("summarize(path) without task rejected: %v", reject.Code)
			}
			t.Fatalf("summarize(path) without task errored: %v", err)
		}
	})

	t.Run("no material", func(t *testing.T) {
		emptyDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(emptyDir, "empty"), 0o750); err != nil {
			testutil.FailErr(t, "mkdir empty", err)
		}
		emptyTool := testSummarizeTool(t, emptyDir)
		_, err := briefingJSON(ctx, emptyTool, SummarizeRequest{Task: "explain", Path: "empty"}, nativefixture.Context(emptyDir))
		assertSummarizeReject(t, err, "SUMMARIZE_NO_MATERIAL")
	})
}

func TestSummarizeModeResolution(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "pkg/a.go", "package main\n")
	tool := testSummarizeTool(t, dir)
	ctx := context.Background()

	inline, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "explain", Content: strings.Repeat("line\n", 50)}, nativefixture.Context(dir))
	testutil.FailErr(t, "inline run", err)
	if got := decodeSummarizeResponse(t, inline).Gather.Mode; got != string(summarize.ModeInline) {
		t.Fatalf("inline mode = %q", got)
	}

	repo, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "explain", Path: "pkg/a.go"}, nativefixture.Context(dir))
	testutil.FailErr(t, "repo run", err)
	if got := decodeSummarizeResponse(t, repo).Gather.Mode; got != string(summarize.ModeRepo) {
		t.Fatalf("repo mode = %q", got)
	}

	hybrid, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "explain", Content: strings.Repeat("line\n", 50), Path: "pkg/a.go"}, nativefixture.Context(dir))
	testutil.FailErr(t, "hybrid run", err)
	if got := decodeSummarizeResponse(t, hybrid).Gather.Mode; got != string(summarize.ModeHybrid) {
		t.Fatalf("hybrid mode = %q", got)
	}
}

func TestSummarizeKeepsLiteralPathsDistinctFromTargetLists(t *testing.T) {
	dir := t.TempDir()
	literal := "pkg/a.go,pkg/b.go"
	for _, path := range []string{literal, "pkg/a.go", "pkg/b.go"} {
		writeFile(t, dir, path, "package pkg\nfunc A() {}\n")
	}
	tool := testSummarizeTool(t, dir)
	for _, tc := range []struct {
		args  SummarizeRequest
		total int
	}{
		{SummarizeRequest{Task: "compare", Path: literal}, 1},
		{SummarizeRequest{Task: "compare", Paths: []string{"pkg/a.go", "pkg/b.go"}}, 2},
	} {
		raw, err := briefingJSON(t.Context(), tool, tc.args, nativefixture.Context(dir))
		testutil.FailErr(t, "summarize targets", err)
		resp := decodeSummarizeResponse(t, raw)
		if resp.Coverage.FilesTotal != tc.total {
			t.Fatalf("coverage for %v = %+v", tc.args, resp.Coverage)
		}
		if tc.total == 1 && (resp.Gather.Path != literal || len(resp.Gather.Paths) != 0) {
			t.Fatalf("literal target was reinterpreted: %+v", resp.Gather)
		}
	}
}

func TestSummarizeMultiPathCursorKeepsEveryTarget(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, 16)
	for i := range paths {
		path := fmt.Sprintf("pkg/file-%02d.go", i)
		writeFile(t, dir, path, fmt.Sprintf("package pkg\nfunc File%02d() {}\n", i))
		paths[i] = path
	}
	caps := summarize.DefaultCaps()
	caps.Pack.SubtreeFanoutMax = 4
	tool := &SummarizeTool{Boundary: nativefixture.Boundary(t), Caps: caps}

	raw, err := briefingJSON(context.Background(), tool, SummarizeRequest{Task: "survey targets", Paths: paths}, nativefixture.Context(dir))
	testutil.FailErr(t, "initial summarize", err)
	resp := decodeSummarizeResponse(t, raw)
	if len(resp.Gather.Paths) != len(paths) || resp.Coverage.FilesTotal != len(paths) {
		t.Fatalf("gather=%d files=%d, want %d", len(resp.Gather.Paths), resp.Coverage.FilesTotal, len(paths))
	}
	if !resp.Coverage.Complete || resp.Coverage.NextCursor == "" {
		t.Fatalf("coverage = %+v", resp.Coverage)
	}

	var continuation *summarize.NextAction
	for i := range resp.NextActions {
		if resp.NextActions[i].Cursor != "" {
			continuation = &resp.NextActions[i]
			break
		}
	}
	if continuation == nil || len(continuation.Paths) != len(paths) {
		t.Fatalf("next actions = %+v", resp.NextActions)
	}
	raw, err = briefingJSON(context.Background(), tool, SummarizeRequest{Task: "survey targets", Cursor: continuation.Cursor, Paths: paths}, nativefixture.Context(dir))
	testutil.FailErr(t, "continued summarize", err)
	continued := decodeSummarizeResponse(t, raw)
	if continued.Coverage.Cursor != continuation.Cursor || continued.Coverage.FilesTotal != len(paths) {
		t.Fatalf("continued coverage = %+v", continued.Coverage)
	}
}

func TestSummarizeWireAssembly(t *testing.T) {
	res := summarize.Result{
		Task: "task",
		Pack: summarize.ContextPack{
			Identity:  []summarize.PackIdentity{{Path: "p.go", Kind: "file", LineCount: 10, ParseHealth: "ok"}},
			Skeleton:  []summarize.PackSymbol{{Path: "p.go", Kind: "func", Name: "A", Line: 2}},
			Substance: []summarize.PackWindow{{Path: "p.go", StartLine: 1, EndLine: 3, Body: "func A() {}"}},
		},
		Anchors:     []summarize.Anchor{{Path: "p.go", Line: 2, Excerpt: "ex", Handle: "summarize#1"}},
		NextActions: []summarize.NextAction{{Tool: "read", Path: "p.go", Why: "why"}},
		Coverage: summarize.Coverage{
			Complete: true, FilesTotal: 3, FilesRepresented: 3, AnchorsReturned: 1,
		},
		Sources: []string{"p.go"},
		Gather: summarize.GatherReport{
			Mode: summarize.ModeRepo, Path: "pkg", Pattern: "func",
			Candidates: 3, Bytes: 100,
		},
		Orchestration: summarize.OrchestrationReport{
			AssembleMs: 5,
		},
	}
	resp := buildSummarizeResponse(res)
	if resp.Task != "task" || resp.Coverage.AnchorsReturned != 1 || resp.Coverage.FilesTotal != 3 {
		t.Fatalf("basic fields = %+v", resp)
	}
	if len(resp.Pack.Identity) != 1 || len(resp.Pack.Skeleton) != 1 || len(resp.Pack.Substance) != 1 {
		t.Fatalf("pack tiers = %+v", resp.Pack)
	}
	if !resp.Coverage.Complete {
		t.Fatalf("coverage = %+v", resp.Coverage)
	}
	if len(resp.Anchors) != 1 || resp.Anchors[0].Handle != "" {
		t.Fatalf("wire anchors omit handle: %+v", resp.Anchors)
	}
	if resp.Gather.Mode != string(summarize.ModeRepo) {
		t.Fatalf("gather = %+v", resp.Gather)
	}
}

func TestSummarizeUsesHostDefaultAnchors(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "pkg/a.go", "package main\n")
	caps := summarize.DefaultCaps()
	tool := &SummarizeTool{
		Boundary: nativefixture.Boundary(t),
		Caps:     caps,
	}
	raw, err := briefingJSON(context.Background(), tool, SummarizeRequest{Task: "explain", Path: "pkg/a.go"}, nativefixture.Context(dir))
	testutil.FailErr(t, "run", err)
	_ = decodeSummarizeResponse(t, raw)
	if got := caps.ClampAnchors(0); got != caps.Anchors.Default {
		t.Fatalf("ClampAnchors(0) = %d want default %d", got, caps.Anchors.Default)
	}
}

func TestSummarizeToolRunsWithoutOptionalDeps(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "pkg/a.go", "package main\nfunc A() {}\n")
	tool := testSummarizeTool(t, dir)
	raw, err := briefingJSON(context.Background(), tool, SummarizeRequest{Task: "explain", Path: "pkg/a.go"}, nativefixture.Context(dir))
	testutil.FailErr(t, "run", err)
	resp := decodeSummarizeResponse(t, raw)
	if len(resp.Pack.Identity) == 0 && len(resp.Pack.Skeleton) == 0 && len(resp.Pack.Substance) == 0 {
		t.Fatal("expected non-empty pack")
	}
}

func TestSummarizePinsAuthorizationAndKeepsReferenceLeadsAtScale(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.22\n")
	writeFile(t, dir, "pkg/target.go", "package pkg\n\nfunc TargetFn() {}\n")
	writeFile(t, dir, "cmd/main.go", "package main\n\nimport \"example.com/app/pkg\"\n\nfunc main() { pkg.TargetFn() }\n")
	for i := range 256 {
		writeFile(t, dir, fmt.Sprintf("noise/file-%03d.go", i), fmt.Sprintf("package noise\nfunc Noise%03d() {}\n", i))
	}

	profile := sandbox.ToolProfile{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"summarize": true}}
	boundary := sandbox.NewBoundary(sandbox.Config{
		ProjectRootRequired: true,
		RejectSymlinkEscape: true,
	}, []sandbox.ToolProfile{profile})
	var profileLookups atomic.Int64
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []sandbox.ToolProfile {
		if sessionID != "large-session" {
			t.Fatalf("profile source session = %q", sessionID)
		}
		profileLookups.Add(1)
		return []sandbox.ToolProfile{profile}
	})
	tctx := testCtxSession(dir, "large-session")
	ctx := tools.SandboxScopeContext(context.Background(), tctx)
	tool := &SummarizeTool{
		Boundary: boundary,
		Caps:     summarize.DefaultCaps(),
		Catalog:  sourcecatalog.New(),
	}
	tool.Caps.Gather.CallSiteMax = 12
	tool.Caps.Gather.NeighborMax = 6

	raw, err := briefingJSON(ctx, tool, SummarizeRequest{Task: "TargetFn callers", Path: "pkg/target.go"}, tctx)
	testutil.FailErr(t, "summarize large repository", err)
	resp := decodeSummarizeResponse(t, raw)
	if !resp.Coverage.Complete {
		t.Fatalf("coverage = %+v", resp.Coverage)
	}
	if len(resp.Pack.CallSites) == 0 || len(resp.Pack.Neighbors) == 0 {
		t.Fatalf("reference leads lost: call_sites=%+v neighbors=%+v", resp.Pack.CallSites, resp.Pack.Neighbors)
	}
	if got := profileLookups.Load(); got != 1 {
		t.Fatalf("effective profile lookups = %d, want one invocation snapshot", got)
	}
}

func testCtxSession(dir, sessionID string) tools.ToolContext {
	ctx := nativefixture.Context(dir)
	ctx.Identity.SessionID = sessionID
	return ctx
}
