package summarize

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func TestBriefingRetainsRelevantSectionAcrossDefinitionDensity(t *testing.T) {
	for _, count := range []int{10, 1000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			source := StructureCandidate{RelPath: "guide.md", Kind: StructureKindFile, StartLine: 1, Head: "# Overview\nGeneral context.\n# Architecture\nThe interface sends requests to the local host.\nThe host owns sessions and tool execution.\n# Installation\nRun setup.\n", Symbols: []StructureSymbol{{Kind: "section", Name: "Overview", Line: 1}, {Kind: "section", Name: "Architecture", Line: 3}, {Kind: "section", Name: "Installation", Line: 6}}}
			lock := StructureCandidate{RelPath: "dependencies.lock", Kind: StructureKindFile, StartLine: 1}
			var body strings.Builder
			for i := range count {
				name := fmt.Sprintf("dependency_%04d", i)
				lock.Symbols = append(lock.Symbols, StructureSymbol{Kind: "key", Name: name, Line: i + 1})
				fmt.Fprintf(&body, "%s=1\n", name)
			}
			lock.Head = body.String()
			pack, _, _ := assembleContextPack(context.Background(), noRerank, "explain architecture", []StructureCandidate{lock, source}, DefaultCaps(), FitEdges{})
			found := false
			for _, window := range pack.Substance {
				if window.Path == "guide.md" && strings.Contains(window.Body, "The host owns sessions") {
					found = true
				}
				if window.Symbol == "Architecture" && strings.Contains(window.Body, "General context") {
					t.Fatalf("section carries unrelated preceding prose: %+v", window)
				}
			}
			if !found {
				t.Fatalf("relevant explanation missing: %+v", pack.Substance)
			}
		})
	}
}

func TestNextActionArgumentsAreExecutableReadRange(t *testing.T) {
	actionInput, err := (NextAction{Tool: "read", Path: "source.go", Lines: "40-63", Why: "Inspect source detail"}).CommandFollowup()
	testutil.FailErr(t, "select explicit active portable entry", err)
	raw, err := json.Marshal(actionInput)
	testutil.FailErr(t, "encode read action", err)
	var action struct {
		Tool string
		Args struct {
			Command string
		}
		Kind string
	}
	testutil.FailErr(t, "decode read action", json.Unmarshal(raw, &action))
	if action.Tool != "command" || action.Args.Command != "sed -n '40,63p' -- 'source.go'" || action.Kind != "inspect" {
		t.Fatalf("action=%s", raw)
	}
}

func TestOverlappingSourceWindowsUseMarginalBudget(t *testing.T) {
	caps := DefaultCaps()
	a := PackWindow{Path: "source.go", StartLine: 1, EndLine: 3, Body: numberWindowBody("first\nsecond\nthird", 1)}
	b := PackWindow{Path: "source.go", StartLine: 2, EndLine: 4, Body: numberWindowBody("second\nthird\nfourth", 2)}
	merged := mergeOverlappingWindows([]PackWindow{a, b})
	if len(merged) != 1 || strings.Count(merged[0].Body, "second") != 1 || windowTokens(caps, merged) >= windowTokens(caps, []PackWindow{a, b}) {
		t.Fatalf("overlap double-counted: %+v", merged)
	}
	if merged[0].Body != numberWindowBody("first\nsecond\nthird\nfourth", 1) {
		t.Fatalf("merged body = %q", merged[0].Body)
	}
}

func TestAdjacentSourceWindowsJoinOnRowBoundaries(t *testing.T) {
	a := PackWindow{Path: "source.go", StartLine: 1, EndLine: 2, Body: numberWindowBody("first\nsecond", 1)}
	b := PackWindow{Path: "source.go", StartLine: 3, EndLine: 4, Body: numberWindowBody("third\nfourth", 3)}
	merged := mergeOverlappingWindows([]PackWindow{a, b})
	if len(merged) != 1 || merged[0].EndLine != 4 {
		t.Fatalf("adjacent windows = %+v", merged)
	}
	if merged[0].Body != numberWindowBody("first\nsecond\nthird\nfourth", 1) {
		t.Fatalf("merged body = %q", merged[0].Body)
	}
	for line, want := range map[int]string{1: "first", 2: "second", 3: "third", 4: "fourth"} {
		if text, ok := hostmarker.NumberedLineAt(merged[0].Body, line); !ok || text != want {
			t.Fatalf("line %d = (%q, %v), want %q", line, text, ok, want)
		}
	}
}

func TestPatternFollowupsKeepAllSearchesWithinRequestedScopes(t *testing.T) {
	req := Request{Paths: []string{"src/network", "tests/network"}, Pattern: "Route"}
	for _, gathered := range []GatherResult{{MatchCount: 20}, {NextCursorPath: "next"}} {
		actions := ensurePatternCoverageNextAction(nil, req, gathered, 0)
		if len(actions) != 2 {
			t.Fatalf("scoped search actions=%+v", actions)
		}
		for i, action := range actions {
			if action.Tool != "grep" || action.Path != req.Paths[i] || action.Pattern != req.Pattern {
				t.Fatalf("search action widened the requested scope: %+v", action)
			}
		}
	}
}

func TestInspectionActionsAreLiteralPortableCommands(t *testing.T) {
	path := "src/quote'$(touch marker);\\native\nfile.go"
	for _, tool := range []string{"read", "grep", "find", "list_dir"} {
		action, err := (NextAction{Tool: tool, Path: path, Pattern: "a'$(false)"}).CommandFollowup()
		testutil.FailErr(t, "select explicit portable action", err)
		raw, err := json.Marshal(action)
		testutil.FailErr(t, "encode actual inspection action", err)
		var wire actionWire
		testutil.FailErr(t, "decode command action", json.Unmarshal(raw, &wire))
		if wire.Tool != "command" || wire.Args.Command == "" || wire.Args.Path != "" {
			t.Fatalf("retired tool schema leaked: %s", raw)
		}
		program, err := commandsurfacetest.Admit(t, []byte(wire.Args.Command), commandsurface.ParseOptions{})
		testutil.FailErr(t, "admit generated portable command", err)
		if len(program.View(t).Statements) != 1 {
			t.Fatal("literal operand injected another statement")
		}
		parsed, err := syntax.NewParser().Parse(strings.NewReader(wire.Args.Command), "fixture")
		testutil.FailErr(t, "parse literal operand using selected parser", err)
		call := parsed.Stmts[0].Cmd.(*syntax.CallExpr)
		pool, err := syntax.NewAllocationBudget(1 << 20)
		testutil.FailErr(t, "admit literal decoding", err)
		got, static, err := expand.StaticLiteral(call.Args[len(call.Args)-1], pool)
		testutil.FailErr(t, "decode selected literal operation", err)
		if !static || got != path {
			t.Fatalf("operand changed: %q", got)
		}
		var restored NextAction
		testutil.FailErr(t, "restore actual command action", json.Unmarshal(raw, &restored))
		again, err := json.Marshal(restored)
		testutil.FailErr(t, "reencode actual command action", err)
		if string(raw) != string(again) {
			t.Fatal("command action roundtrip changed")
		}
	}
	for _, path := range []string{"bad\x00path", "bad\xffpath"} {
		if _, err := (NextAction{Tool: "read", Path: path}).CommandFollowup(); err == nil {
			t.Fatal("unrepresentable command source silently changed")
		}
	}
	if _, err := json.Marshal(NextAction{Tool: "read", Path: "source", Lines: "1-2;false"}); err == nil {
		t.Fatal("invalid range admitted")
	}
}

func TestOrdinarySummarizeRetainsReachableStructuredAction(t *testing.T) {
	raw, err := json.Marshal(NextAction{Tool: "read", Path: "source.go", Lines: "40-63"})
	testutil.FailErr(t, "encode ordinary structured action", err)
	var action actionWire
	testutil.FailErr(t, "inspect ordinary action", json.Unmarshal(raw, &action))
	if action.Tool != "read" || action.Args.Path != "source.go" || action.Args.Offset != 40 || action.Args.Limit != 24 || action.Args.Command != "" {
		t.Fatalf("ordinary consumer prematurely activated portable entry: %s", raw)
	}
}
