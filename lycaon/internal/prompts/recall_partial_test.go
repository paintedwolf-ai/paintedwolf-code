package prompts_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func renderRecallPartial(t *testing.T, vars map[string]any) string {
	t.Helper()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.Render(context.Background(), "units/native-recall-tool.md", vars)
	testutil.FailErr(t, "render native-recall-tool unit", err)
	return out
}

// Widening is a topology fact: a root session may reach other sessions, a
// worker leg may not. The partial teaches it only where the call would succeed.
func TestRecallPartialTeachesWideningOnlyToRoot(t *testing.T) {
	root := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": true, "recall_may_widen": true})
	for _, want := range []string{"[compacted …]", `widen: "project"`, "`scope_empty` means dispatch"} {
		if !strings.Contains(root, want) {
			t.Fatalf("root render missing %q:\n%s", want, root)
		}
	}

	worker := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": true, "recall_may_widen": false})
	for _, banned := range []string{"widen", "worker legs", "finished leg's envelope", "dispatch"} {
		if strings.Contains(worker, banned) {
			t.Fatalf("worker render must not teach %q:\n%s", banned, worker)
		}
	}
	for _, want := range []string{"[compacted …]", "`scope_empty` means go observe it"} {
		if !strings.Contains(worker, want) {
			t.Fatalf("worker render missing %q:\n%s", want, worker)
		}
	}

	recordOnly := renderRecallPartial(t, map[string]any{"profile_has_recall": true, "profile_has_recall_query": false, "recall_may_widen": true})
	for _, banned := range []string{"widen", "handle:", "scope_empty", "[compacted …]"} {
		if strings.Contains(recordOnly, banned) {
			t.Fatalf("record-only native-recall-tool unit must not teach %q:\n%s", banned, recordOnly)
		}
	}
	if !strings.Contains(recordOnly, `recall(record={view:"help"})`) {
		t.Fatalf("record-only native-recall-tool unit missing help guidance:\n%s", recordOnly)
	}
}

func TestRecallMayWidenFollowsRenderRole(t *testing.T) {
	coordReader, err := prompts.DeclaredReader(nil, "implement_investigate")
	testutil.FailErr(t, "DeclaredReader implement_investigate", err)
	coordinator := coordReader.Facts()
	if v, _ := coordinator["recall_may_widen"].(bool); !v {
		t.Fatalf("coordinator vars must allow widening: %#v", coordinator["recall_may_widen"])
	}
	workerReader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	worker := workerReader.Facts()
	if v, ok := worker["recall_may_widen"].(bool); !ok || v {
		t.Fatalf("worker vars must deny widening: %#v", worker["recall_may_widen"])
	}
}

func TestProjectedRecallPromptVarsDistinguishQueryAndPerViewAuthority(t *testing.T) {
	scopes := sandbox.PathScopeRegistry{}
	parseProfile := func(raw string) sandbox.ToolProfile {
		t.Helper()
		p, err := sandbox.ParseToolProfile([]byte(raw), scopes)
		testutil.FailErr(t, "parse profile", err)
		return p
	}
	factsFor := func(p sandbox.ToolProfile, offered, deferred []string, rootCount int) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: rootCount,
			HasGit:    rootCount > 0,
		}, prompts.TurnProjection{
			ProfileID: p.ID,
			Plan:      toolsurface.Compile(offered, deferred),
			Offered:   offered,
		})
		testutil.FailErr(t, "NewReader", err)
		return reader.Facts()
	}

	// 1. Legacy record-only profile (read_review without recall): query is FALSE,
	// workflow.review is TRUE, and worker-citation-grounding omits recall(query=...).
	recordOnly := parseProfile("id: rec_only\ntools:\n  read_review: sticky\n")
	recFacts := factsFor(recordOnly, []string{"recall"}, nil, 1)
	if recFacts["profile_has_recall"] != true || recFacts["profile_has_recall_query"] != false ||
		recFacts["profile_has_recall_workflow_review"] != true || recFacts["profile_has_recall_source_history"] != false {
		t.Fatalf("record-only facts mismatch: recall=%v query=%v review=%v source=%v",
			recFacts["profile_has_recall"], recFacts["profile_has_recall_query"],
			recFacts["profile_has_recall_workflow_review"], recFacts["profile_has_recall_source_history"])
	}

	// 2. Generic recall without source.history: query is TRUE, source.history is FALSE.
	genericNoSource := parseProfile("id: generic_no_source\ntools:\n  recall: sticky\n  command: sticky\n")
	genFacts := factsFor(genericNoSource, []string{"recall", "command"}, nil, 1)
	if genFacts["profile_has_recall_query"] != true || genFacts["profile_has_recall_source_history"] != false {
		t.Fatalf("generic recall without source.history must keep query=true source_history=false: query=%v source=%v",
			genFacts["profile_has_recall_query"], genFacts["profile_has_recall_source_history"])
	}

	// 3. Permitted vs explicitly denied source.history flips profile_has_recall_source_history.
	withSource := parseProfile("id: with_source\ntools:\n  recall: sticky\nrecall_views:\n  - source.history\n  - held.call\n")
	if f := factsFor(withSource, []string{"recall"}, nil, 1); f["profile_has_recall_source_history"] != true {
		t.Fatalf("permitted source.history expected true, got %v", f["profile_has_recall_source_history"])
	}
	deniedSource := parseProfile("id: denied_source\ntools:\n  recall: sticky\nrecall_views:\n  - source.history\ndeny_recall_views:\n  - source.history\n")
	if f := factsFor(deniedSource, []string{"recall"}, nil, 1); f["profile_has_recall_source_history"] != false {
		t.Fatalf("explicitly denied source.history expected false, got %v", f["profile_has_recall_source_history"])
	}

	// 4. Rootless denies root-scoped source.history while keeping session-scoped held.call.
	rootless := factsFor(withSource, []string{"recall"}, nil, 0)
	if rootless["profile_has_recall_source_history"] != false || rootless["profile_has_recall_held_call"] != true {
		t.Fatalf("rootless facts mismatch: source=%v held=%v",
			rootless["profile_has_recall_source_history"], rootless["profile_has_recall_held_call"])
	}

	// 5. Deferred recall is NOT offered; profile_can_request.recall tracks request_tools presence.
	defWithLoader := factsFor(withSource, []string{"request_tools"}, []string{"recall"}, 1)
	if defWithLoader["profile_has_recall"] != false || defWithLoader["profile_has_recall_source_history"] != false {
		t.Fatalf("deferred recall must not report offered facts: recall=%v source=%v",
			defWithLoader["profile_has_recall"], defWithLoader["profile_has_recall_source_history"])
	}
	canReq, _ := defWithLoader["profile_can_request"].(map[string]bool)
	if !canReq["recall"] {
		t.Fatalf("deferred recall with request_tools must set profile_can_request.recall=true")
	}
	defNoLoader := factsFor(withSource, nil, []string{"recall"}, 1)
	if defNoLoader["profile_has_recall"] != false || defNoLoader["profile_has_request_tools"] != false {
		t.Fatalf("deferred recall without loader mismatch: recall=%v loader=%v",
			defNoLoader["profile_has_recall"], defNoLoader["profile_has_request_tools"])
	}

	// 6. Explicit projected schema overrides broader profile grants (empty map, query-only, narrowed view enum).
	factsWithExplicit := func(p sandbox.ToolProfile, proj map[string]map[string]any) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: 1,
			HasGit:    true,
		}, prompts.TurnProjection{
			ProfileID:        p.ID,
			Plan:             toolsurface.Compile([]string{"recall"}, nil),
			Offered:          []string{"recall"},
			ProjectedSchemas: proj,
		})
		testutil.FailErr(t, "NewReader explicit", err)
		return reader.Facts()
	}
	emptyProj := factsWithExplicit(withSource, map[string]map[string]any{})
	if emptyProj["profile_has_recall_query"] != false || emptyProj["profile_has_recall_source_history"] != false ||
		emptyProj["profile_has_recall_held_call"] != false {
		t.Fatalf("explicit empty projected map must certify zero recall capabilities: query=%v source=%v held=%v",
			emptyProj["profile_has_recall_query"], emptyProj["profile_has_recall_source_history"], emptyProj["profile_has_recall_held_call"])
	}
	queryOnlyProj := factsWithExplicit(withSource, map[string]map[string]any{
		"recall": {"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
	})
	if queryOnlyProj["profile_has_recall_query"] != true || queryOnlyProj["profile_has_recall_source_history"] != false {
		t.Fatalf("query-only projected schema must disable record view facts: query=%v source=%v",
			queryOnlyProj["profile_has_recall_query"], queryOnlyProj["profile_has_recall_source_history"])
	}
	narrowedEnumProj := factsWithExplicit(withSource, map[string]map[string]any{
		"recall": {
			"type": "object",
			"properties": map[string]any{
				"record": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"view": map[string]any{"type": "string", "enum": []any{"held.call"}},
					},
				},
			},
		},
	})
	if narrowedEnumProj["profile_has_recall_held_call"] != true || narrowedEnumProj["profile_has_recall_source_history"] != false ||
		narrowedEnumProj["profile_has_recall_query"] != false {
		t.Fatalf("narrowed record.view enum must allow only held.call: held=%v source=%v query=%v",
			narrowedEnumProj["profile_has_recall_held_call"], narrowedEnumProj["profile_has_recall_source_history"], narrowedEnumProj["profile_has_recall_query"])
	}
}

func TestTerminalEvidenceSkillReferenceFollowsTerminalOutputAuthority(t *testing.T) {
	scopes := sandbox.PathScopeRegistry{}
	parseProfile := func(raw string) sandbox.ToolProfile {
		t.Helper()
		p, err := sandbox.ParseToolProfile([]byte(raw), scopes)
		testutil.FailErr(t, "parse profile", err)
		return p
	}
	factsFor := func(p sandbox.ToolProfile, offered []string) map[string]any {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  []sandbox.ToolProfile{p},
			RootCount: 1,
			HasGit:    true,
		}, prompts.TurnProjection{
			ProfileID: p.ID,
			Plan:      toolsurface.Compile(offered, nil),
			Offered:   offered,
		})
		testutil.FailErr(t, "NewReader "+p.ID, err)
		return reader.Facts()
	}

	fullOffered := []string{"recall", "terminal_open", "terminal_send", "terminal_snapshot", "terminal_close"}

	// 1. Permitted profile exposes both terminal.output and terminal_snapshot capabilities.
	permitted := parseProfile("id: term_permitted\ntools:\n  recall: sticky\n  terminal_open: sticky\n  terminal_send: true\n  terminal_snapshot: true\n  terminal_close: sticky\nrecall_views:\n  - terminal.output\n")
	permFacts := factsFor(permitted, fullOffered)
	if permFacts["profile_has_recall_terminal_output"] != true || permFacts["profile_has_terminal_snapshot"] != true {
		t.Fatalf("permitted profile facts mismatch: terminal_output=%v snapshot=%v",
			permFacts["profile_has_recall_terminal_output"], permFacts["profile_has_terminal_snapshot"])
	}

	// 2. Restricted profile retaining held terminal controls (including terminal_snapshot)
	// while denying terminal.output clears profile_has_recall_terminal_output while keeping terminal_snapshot.
	restricted := parseProfile("id: term_restricted\ntools:\n  recall: sticky\n  terminal_open: sticky\n  terminal_send: true\n  terminal_snapshot: true\n  terminal_close: sticky\ndeny_tools:\n  - terminal_read\nrecall_views:\n  - held.call\n")
	restFacts := factsFor(restricted, fullOffered)
	if restFacts["profile_has_recall_terminal_output"] != false || restFacts["profile_has_terminal_snapshot"] != true {
		t.Fatalf("restricted profile facts mismatch: terminal_output=%v snapshot=%v",
			restFacts["profile_has_recall_terminal_output"], restFacts["profile_has_terminal_snapshot"])
	}

	// 3. Profile denying both terminal.output and terminal_snapshot clears both capabilities.
	noSnapshot := parseProfile("id: term_no_snap\ntools:\n  recall: sticky\n  terminal_open: sticky\n  terminal_send: true\n  terminal_close: sticky\ndeny_tools:\n  - terminal_read\n  - terminal_snapshot\n")
	noSnapFacts := factsFor(noSnapshot, []string{"recall", "terminal_open", "terminal_send", "terminal_close"})
	if noSnapFacts["profile_has_recall_terminal_output"] != false || noSnapFacts["profile_has_terminal_snapshot"] != false {
		t.Fatalf("no-snapshot profile facts mismatch: terminal_output=%v snapshot=%v",
			noSnapFacts["profile_has_recall_terminal_output"], noSnapFacts["profile_has_terminal_snapshot"])
	}
}
