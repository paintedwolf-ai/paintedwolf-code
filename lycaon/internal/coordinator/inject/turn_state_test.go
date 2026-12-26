package inject_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRenderTurnStateBlock(t *testing.T) {
	root := testConfigRoot(t)
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}))

	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	withProgress, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"],
		Offered:   (plans["implement_investigate"]).ImmediateNames(),
	})
	testutil.FailErr(t, "NewReader implement_investigate", err)
	withoutProgress, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, []string{"read_file"}, map[string]bool{"read_file": true}),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader without progress", err)

	t.Run("empty inputs render empty", func(t *testing.T) {
		block, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-empty", inject.TurnStateInjectInput{Reader: withProgress})
		testutil.FailErr(t, "RenderTurnStateBlock", err)
		if block != "" {
			t.Fatalf("expected empty block, got: %q", block)
		}
	})

	// Whatever refuses a start is said where a start can be tried, and nowhere else.
	t.Run("coordination turned off", func(t *testing.T) {
		withTask, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, []string{"task"}, map[string]bool{"task": true}),
			Declared:  true,
		})
		testutil.FailErr(t, "NewReader with task", err)
		for name, in := range map[string]inject.TurnStateInjectInput{
			"standing rule":    {CoordinationRule: &inject.CoordinationRule{Name: "approvals/rules/deny-coordination", Scope: "project"}},
			"unreadable rules": {CoordinationRuleUnread: true},
		} {
			for canStart, reader := range map[bool]prompts.Reader{true: withTask, false: withoutProgress} {
				in.Reader = reader
				block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "sess-rule", in)
				testutil.FailErr(t, "RenderTurnStateBlock", err)
				if said := block != ""; said != canStart {
					t.Errorf("%s: said = %v with the task tool = %v", name, said, canStart)
				}
			}
		}
	})

	t.Run("zero reader fails closed", func(t *testing.T) {
		if _, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-zero", inject.TurnStateInjectInput{}); err == nil {
			t.Fatal("expected zero Reader to fail closed")
		}
	})

	t.Run("progress missing with update_progress", func(t *testing.T) {
		block, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-progress", inject.TurnStateInjectInput{
			ProgressMissing: true,
			Reader:          withProgress,
		})
		testutil.FailErr(t, "RenderTurnStateBlock", err)
		if !strings.Contains(block, "No progress rows are stored") {
			t.Fatalf("expected missing-progress warning, got: %q", block)
		}
	})

	t.Run("progress missing without update_progress", func(t *testing.T) {
		block, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-progress-no-tool", inject.TurnStateInjectInput{
			ProgressMissing: true,
			Reader:          withoutProgress,
		})
		testutil.FailErr(t, "RenderTurnStateBlock", err)
		if strings.Contains(block, "No progress rows are stored") {
			t.Fatalf("unexpected missing-progress warning without tool, got: %q", block)
		}
	})

	t.Run("verify required", func(t *testing.T) {
		_, err := inject.RenderTurnStateBlock(context.Background(), renderer, "sess-verify", inject.TurnStateInjectInput{
			VerifyRequired: true,
			Reader:         withProgress,
		})
		testutil.FailErr(t, "RenderTurnStateBlock", err)
	})
}

func TestTurnStateCarriesCurrentProgressSnapshot(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	withProgress, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"],
		Offered:   (plans["implement_investigate"]).ImmediateNames(),
	})
	testutil.FailErr(t, "NewReader implement_investigate", err)
	snapshot := `{"rows":[{"id":"p1","state":"pending","label":"Deliver"}],"summary":{"pending":1,"done":0,"na":0,"optional":0},"unaccounted_results":[{"handle":"res-worker-1","worker":"worker-one","status":"done","summary":"completed"}]}`
	block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "snapshot", inject.TurnStateInjectInput{ProgressSnapshot: snapshot, Reader: withProgress})
	testutil.FailErr(t, "render current progress", err)
	for _, value := range []string{"p1", "res-worker-1", "worker-one", "Deliver"} {
		if !strings.Contains(block, value) {
			t.Fatalf("snapshot omitted %q: %s", value, block)
		}
	}
}

// Every roster state renders its row and the values the host supplied, and
// names a tool only when the request offers it.
func TestTurnStateRosterRendersEveryState(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	stateTools := map[string][]string{
		"asking":     {"answer_decision"},
		"delivered":  {"preview_overlay", "promote_overlay", "reject_overlay", "shelve_overlay", "instruct_worker"},
		"failed":     {"instruct_worker"},
		"idle":       {"instruct_worker"},
		"working":    nil,
		"waiting":    nil,
		"planned":    nil,
		"recovering": nil,
	}
	var allVisible []string
	allLoaded := map[string]bool{}
	for _, tools := range stateTools {
		for _, tool := range tools {
			if !allLoaded[tool] {
				allLoaded[tool] = true
				allVisible = append(allVisible, tool)
			}
		}
	}
	withStateTools, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, allVisible, allLoaded),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader withStateTools", err)
	withoutStateTools, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   readerDeclaredOffer(profiles, prompts.CoordinatorProfileID, []string{"recall"}, map[string]bool{"recall": true}),
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader withoutStateTools", err)
	for state, tools := range stateTools {
		row := map[string]any{
			"name": "w-" + state, "agent": "implementer", "scope_mode": "write", "state": state,
			"about": "about-" + state, "question": "question-" + state,
			"result_handle": "handle-" + state, "result_disposition": "open",
			"changed": []string{"changed/" + state}, "read": []string{"read/" + state},
		}
		for _, offered := range []bool{true, false} {
			in := inject.TurnStateInjectInput{Workers: []map[string]any{row}, Reader: withoutStateTools}
			if offered {
				in.Reader = withStateTools
			}
			block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "roster-"+state, in)
			testutil.FailErr(t, "render roster "+state, err)
			for _, value := range []string{"w-" + state, "about-" + state, "question-" + state, "handle-" + state, "changed/" + state, "read/" + state} {
				if !strings.Contains(block, value) {
					t.Errorf("%s (offered=%v) omitted %q: %s", state, offered, value, block)
				}
			}
			for _, tool := range tools {
				if strings.Contains(block, "`"+tool+"`") != offered {
					t.Errorf("%s (offered=%v) mentions %s wrongly: %s", state, offered, tool, block)
				}
			}
		}
	}
}

func coordinatorTurnReader(t *testing.T) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	return reader
}

func TestTurnStateNamesOmittedWorkers(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	coordReader := coordinatorTurnReader(t)
	block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "roster-omitted", inject.TurnStateInjectInput{
		Reader:         coordReader,
		Workers:        []map[string]any{{"name": "shown", "agent": "explorer", "state": "idle"}},
		WorkersOmitted: 7,
	})
	testutil.FailErr(t, "render omitted roster", err)
	if !strings.Contains(block, "shown") || !strings.Contains(block, "7") {
		t.Fatalf("omitted workers not counted: %s", block)
	}
}

func TestTurnStateOrientationFollowsPerResultOps(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	coordReader := coordinatorTurnReader(t)
	block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "p9-working", inject.TurnStateInjectInput{
		Reader: coordReader,
		Workers: []map[string]any{{
			"name":                     "builder",
			"agent":                    "implementer",
			"scope_mode":               "write",
			"state":                    "working",
			"about":                    "Second round",
			"result_handle":            "result-job-1",
			"result_disposition":       "open",
			"result_ops":               []string{"preview", "promote", "review"},
			"earlier_unresolved_count": 2,
		}},
	})
	testutil.FailErr(t, "RenderTurnStateBlock", err)
	for _, want := range []string{"`preview_overlay`", "`promote_overlay`", `worker_history(worker="builder")`, "2"} {
		if !strings.Contains(block, want) {
			t.Fatalf("turn-state missing %q:\n%s", want, block)
		}
	}
	for _, forbid := range []string{"`reject_overlay`", "`shelve_overlay`"} {
		if strings.Contains(block, forbid) {
			t.Fatalf("turn-state offered %s while working:\n%s", forbid, block)
		}
	}

	// Delivered worker with open changes admits all four overlay tools.
	deliveredBlock, err := inject.RenderTurnStateBlock(t.Context(), renderer, "p9-delivered", inject.TurnStateInjectInput{
		Reader: coordReader,
		Workers: []map[string]any{{
			"name":               "builder",
			"agent":              "implementer",
			"scope_mode":         "write",
			"state":              "delivered",
			"about":              "Second round",
			"result_handle":      "result-job-2",
			"result_disposition": "open",
			"result_ops":         []string{"preview", "promote", "reject", "shelve", "review"},
		}},
	})
	testutil.FailErr(t, "RenderTurnStateBlock delivered", err)
	for _, want := range []string{"`preview_overlay`", "`promote_overlay`", "`reject_overlay`", "`shelve_overlay`"} {
		if !strings.Contains(deliveredBlock, want) {
			t.Fatalf("delivered turn-state missing %q:\n%s", want, deliveredBlock)
		}
	}
}

func TestTurnStateInstructWorkerAdviceFollowsCoordinationGateMatrix(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	coordReader := coordinatorTurnReader(t)

	idleRow := map[string]any{"name": "w-idle", "agent": "implementer", "state": "idle"}
	deliveredRow := map[string]any{
		"name":               "w-deliv",
		"agent":              "implementer",
		"scope_mode":         "write",
		"state":              "delivered",
		"result_handle":      "res-1",
		"result_disposition": "open",
		"result_ops":         []string{"preview", "promote", "reject", "shelve"},
	}
	failedRow := map[string]any{
		"name":          "w-fail",
		"agent":         "implementer",
		"state":         "failed",
		"result_handle": "res-2",
	}

	rosters := []struct {
		name           string
		workers        []map[string]any
		hasResultTools bool
	}{
		{name: "idle", workers: []map[string]any{idleRow}},
		{name: "delivered", workers: []map[string]any{deliveredRow}, hasResultTools: true},
		{name: "failed", workers: []map[string]any{failedRow}},
		{name: "mixed", workers: []map[string]any{idleRow, deliveredRow, failedRow}, hasResultTools: true},
	}
	gates := []struct {
		name         string
		rule         *inject.CoordinationRule
		unread       bool
		wantInstruct bool
		wantNotice   string
	}{
		{name: "no_rule", wantInstruct: true},
		{name: "rule", rule: &inject.CoordinationRule{Name: "approvals/rules/deny-coordination", Scope: "project"}, wantInstruct: false, wantNotice: "turns worker coordination off"},
		{name: "rules_unreadable", unread: true, wantInstruct: false, wantNotice: "cannot be read right now"},
	}

	for _, roster := range rosters {
		for _, gate := range gates {
			t.Run(roster.name+"/"+gate.name, func(t *testing.T) {
				block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "matrix", inject.TurnStateInjectInput{
					Reader:                 coordReader,
					Workers:                roster.workers,
					CoordinationRule:       gate.rule,
					CoordinationRuleUnread: gate.unread,
				})
				testutil.FailErr(t, "RenderTurnStateBlock", err)
				if got := strings.Contains(block, "`instruct_worker`"); got != gate.wantInstruct {
					t.Fatalf("instruct_worker advised = %v, want %v:\n%s", got, gate.wantInstruct, block)
				}
				if gate.wantNotice != "" && !strings.Contains(block, gate.wantNotice) {
					t.Fatalf("missing refusal notice %q:\n%s", gate.wantNotice, block)
				}
				if roster.hasResultTools {
					for _, tool := range []string{"`preview_overlay`", "`promote_overlay`", "`reject_overlay`", "`shelve_overlay`", "`update_progress`"} {
						if !strings.Contains(block, tool) {
							t.Fatalf("missing remaining tool %s:\n%s", tool, block)
						}
					}
				}
			})
		}
	}
}
