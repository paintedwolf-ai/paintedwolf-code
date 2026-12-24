package contract

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestWorkerCopyBranchCoverageAndMissingFacts(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	engine := contractcheck.BundledPromptEngineForRoot(t)
	renderer := prompts.NewInjectRenderer(engine)

	roundBranches := map[string]bool{}
	for _, ws := range []string{"", "refreshed", "reset", "restarted", "retained"} {
		for _, prior := range []string{"", "shelved", "open"} {
			for _, withInst := range []bool{false, true} {
				var inst []inject.WorkerMessageLine
				if withInst {
					inst = []inject.WorkerMessageLine{{Seq: 1, Body: "check"}}
				}
				block, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "s-br", inject.WorkerRoundFrame{
					Ordinal: 2, Charter: api.WorkerTaskCharter{Goal: "goal"}, Instructions: inst, Workspace: ws, PriorChange: prior,
					EarlierResults: []string{"res-1"},
				})
				contractcheck.FailErr(t, "RenderWorkerRoundBlock", err)
				if block.Header == "" {
					t.Fatalf("empty worker round header for ws=%q prior=%q", ws, prior)
				}
				roundBranches[block.Header] = true
			}
		}
	}
	if len(roundBranches) < 8 {
		t.Fatalf("worker-round conditional branches collapsed to %d distinct renders", len(roundBranches))
	}

	// Every state of the message lines renders its own text, and the read
	// commands follow whether this reader can query the records.
	records, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader coordinator", err)
	msgBranches := map[string]bool{}
	want := 0
	for _, reader := range []prompts.Reader{{}, records} {
		for _, status := range []inject.CoordinatorMessageStatus{
			{UnreadMessages: 1, UnreadWorkers: 1},
			{UnreadMessages: 3, UnreadWorkers: 2},
			{AwaitingReply: []string{"w1"}},
			{AwaitingReply: []string{"w1", "w2", "w3", "w4"}},
			{UnreadMessages: 3, UnreadWorkers: 2, AwaitingReply: []string{"w1", "w2"}},
		} {
			text, err := inject.RenderCoordinatorMessageStatus(context.Background(), renderer, reader, "s-msg", status)
			contractcheck.FailErr(t, "RenderCoordinatorMessageStatus", err)
			msgBranches[text] = true
			want++
		}
		for _, status := range []inject.WorkerMessageStatus{
			{Round: 2, LeftOut: 1}, {Round: 2, LeftOut: 4}, {UnreadNotes: 1}, {UnreadNotes: 3},
			{Round: 2, LeftOut: 1, UnreadNotes: 1}, {Round: 2, LeftOut: 4, UnreadNotes: 3},
		} {
			text, err := inject.RenderWorkerMessageStatus(context.Background(), renderer, reader, "s-msg", status)
			contractcheck.FailErr(t, "RenderWorkerMessageStatus", err)
			msgBranches[text] = true
			want++
		}
	}
	for _, shownBefore := range []bool{false, true} {
		block, err := inject.RenderWorkerInstruction(context.Background(), renderer, "s-msg", inject.WorkerMessageLine{Seq: 1, ReplyToSeq: 1, Body: "note", ArtifactRef: "art-1"}, shownBefore)
		contractcheck.FailErr(t, "RenderWorkerInstruction", err)
		msgBranches[block.Header] = true
		want++
	}
	if len(msgBranches) != want {
		t.Fatalf("worker message states render %d distinct texts, want %d", len(msgBranches), want)
	}

	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	results, err := oar.CheckRuleFiles(context.Background(), nil, oar.RuleCheckOptions{
		SchemaDir:        filepath.Join(root, "schemas"),
		EffectiveCatalog: extpackstest.StockCatalog(t),
	})
	contractcheck.FailErr(t, "check OAR rules", err)
	for _, res := range results {
		if res.Scenarios == 0 {
			t.Errorf("OAR rule %s (%s) declares 0 scenarios", res.RuleID, res.Path)
		}
	}

	if reader, err := prompts.NewReader(prompts.HostFacts{}, prompts.TurnProjection{
		Declared: true,
	}); err == nil || reader.Valid() {
		t.Fatalf("withheld ProfileID succeeded: valid=%v err=%v", reader.Valid(), err)
	}
	outVars := map[string]any{}
	if err := prompts.MergeCoordinatorPromptVars("", prompts.ExecutionModePromptTransition{}, "", outVars); err == nil {
		t.Fatalf("withheld SurfaceID succeeded: vars=%v", outVars)
	}

	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	contractcheck.FailErr(t, "new OAR loader", err)
	rs, err := loader.LoadEffectivePolicy()
	contractcheck.FailErr(t, "load effective policy", err)
	checkedMissing := 0
	for _, rule := range rs.All() {
		if !strings.HasPrefix(rule.ID, "INSTRUCT_WORKER_") &&
			!strings.HasPrefix(rule.ID, "OVERLAY_SHELVE_") &&
			!strings.HasPrefix(rule.ID, "TASK_REVIEW_") &&
			rule.ID != "WORKER_CANCEL_TERMINAL" {
			continue
		}
		if rule.When != "" {
			matched, evalErr := oar.EvaluateCondition(rule.When, oar.NewGuardContext())
			if evalErr != nil || matched {
				t.Errorf("rule %s fired or errored without required facts: matched=%v err=%v", rule.ID, matched, evalErr)
			}
		}
		seenBindings := map[string]bool{}
		for _, field := range []string{
			rule.Copy.Title, rule.Copy.What, rule.Copy.Cause, rule.Copy.Why,
			rule.Copy.Fix, rule.Copy.Instead, rule.Copy.Message,
		} {
			bindings, parseErr := oarcore.ParseCopy(field)
			contractcheck.FailErr(t, "parse rule copy "+rule.ID, parseErr)
			for _, b := range bindings {
				if seenBindings[b.Name] {
					continue
				}
				seenBindings[b.Name] = true
				checkedMissing++
				rendered := oar.RenderRuleCopy(rule, map[string]any{b.Name: struct{}{}})
				if len(rendered) != 0 {
					t.Errorf("rule %s with invalid copy fact %s emitted copy %v", rule.ID, b.Name, rendered)
				}
			}
		}
	}
	if checkedMissing == 0 {
		t.Fatal("no worker rule copy bindings checked")
	}
}

func TestWorkerCopyLifetimesAndSkillHistory(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	standingPatterns := []string{
		"lycaon/config/packs/painted-wolf/*/agents/prompts/*.md",
		"lycaon/config/packs/painted-wolf/*/shared/partials/*.md",
	}
	for _, pat := range standingPatterns {
		files, err := filepath.Glob(filepath.Join(root, pat))
		contractcheck.FailErr(t, "glob standing templates", err)
		for _, file := range files {
			raw, err := os.ReadFile(file)
			contractcheck.FailErr(t, "read "+file, err)
			for _, v := range extractTemplateRootVars(string(raw)) {
				if volatilePromptVars[v] {
					t.Errorf("standing template %s reads volatile fact %q", filepath.Base(file), v)
				}
			}
		}
	}
	for _, sk := range stockSkillCorpus(t) {
		for _, v := range extractTemplateRootVars(sk.Body) {
			if volatilePromptVars[v] {
				t.Errorf("skill %s reads volatile fact %q", sk.Name, v)
			}
		}
		for _, rel := range sk.MarkdownResources() {
			body, err := sk.ReadResource(rel)
			contractcheck.FailErr(t, "read skill resource", err)
			for _, v := range extractTemplateRootVars(string(body)) {
				if volatilePromptVars[v] {
					t.Errorf("skill resource %s/%s reads volatile fact %q", sk.Name, rel, v)
				}
			}
		}
	}

	renderer := prompts.NewInjectRenderer(contractcheck.BundledPromptEngineForRoot(t))
	sessBuild := &api.Session{Posture: api.SessionPostureBuild}
	prefixBefore := renderCoordinatorTripartiteForRunContext(t, api.CoordinatorRunContext{}, sessBuild, surface.HostLoopWakeSentinel, nil, surface.SurfaceImplementDispatch)
	prefixAfter := renderCoordinatorTripartiteForRunContext(t, api.CoordinatorRunContext{}, sessBuild, surface.HostLoopWakeSentinel, WorkerCompletionHistory("implementer"), surface.SurfaceImplementDispatch)
	if prefixBefore != prefixAfter {
		t.Fatal("standing coordinator prefix changed across volatile worker completion")
	}

	coordReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader coordinator", err)
	tsWorking, err := inject.RenderTurnStateBlock(context.Background(), renderer, "s-life", inject.TurnStateInjectInput{
		Reader:  coordReader,
		Workers: []map[string]any{{"name": "w1", "agent": "implementer", "state": "working"}},
	})
	contractcheck.FailErr(t, "turn state working", err)
	tsAsking, err := inject.RenderTurnStateBlock(context.Background(), renderer, "s-life", inject.TurnStateInjectInput{
		Reader:  coordReader,
		Workers: []map[string]any{{"name": "w1", "agent": "implementer", "state": "asking", "question": "Use v2?"}},
	})
	contractcheck.FailErr(t, "turn state asking", err)
	if tsWorking == tsAsking {
		t.Fatal("turn-state frame did not reflect volatile worker transition")
	}

	prefixSynthesis := renderCoordinatorTripartiteForRunContext(t, api.CoordinatorRunContext{}, sessBuild, surface.HostLoopWakeSentinel, nil, surfaceImplementSynthesis)
	if prefixBefore == prefixSynthesis {
		t.Fatal("standing coordinator prefix did not re-render when slow surface changed")
	}

	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	plans, err := surface.CompileToolPlans(1)
	contractcheck.FailErr(t, "compile tool plans", err)
	plan := plans[surface.SurfaceImplementDispatch]
	loaded := map[string]bool{}
	for _, name := range plan.AddressableNames() {
		loaded[name] = true
	}
	readerA, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		HasGit:    true,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surface.SurfaceImplementDispatch,
		Plan:      readerLoadedPlan(plan, loaded),
		Offered:   readerLoadedOffer(plan, nil, loaded),
	})
	contractcheck.FailErr(t, "skill reader A", err)
	varsA, err := prompts.SkillVars(readerA)
	contractcheck.FailErr(t, "skill vars A", err)
	for _, sk := range stockSkillCorpus(t) {
		if sk.Name != "orchestrate-a-large-task" {
			continue
		}
		before := renderSkillParts(t, sk, varsA)
		after := renderSkillParts(t, sk, varsA)
		for i := range before {
			if before[i].Text != after[i].Text {
				t.Fatalf("skill read part %s mutated across volatile state", before[i].Label)
			}
		}
	}
}

func TestWorkerCopyAbsentStates(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	renderer := prompts.NewInjectRenderer(contractcheck.BundledPromptEngineForRoot(t))

	coordReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	contractcheck.FailErr(t, "DeclaredReader coordinator", err)
	emptyTurnState, err := inject.RenderTurnStateBlock(context.Background(), renderer, "s-empty", inject.TurnStateInjectInput{Reader: coordReader})
	contractcheck.FailErr(t, "empty turn state", err)
	if emptyTurnState != "" {
		t.Fatalf("expected empty turn-state block with no workers or gates, got %q", emptyTurnState)
	}

	emptyStatus, err := inject.RenderCoordinatorMessageStatus(context.Background(), renderer, prompts.Reader{}, "s-empty", inject.CoordinatorMessageStatus{})
	contractcheck.FailErr(t, "empty message status", err)
	emptyWorker, err := inject.RenderWorkerMessageStatus(context.Background(), renderer, prompts.Reader{}, "s-empty", inject.WorkerMessageStatus{Round: 1})
	contractcheck.FailErr(t, "nothing to tell the worker", err)
	if emptyStatus != "" || emptyWorker != "" {
		t.Fatalf("lines with nothing to tell: %q, %q", emptyStatus, emptyWorker)
	}

	emptyRound, err := inject.RenderWorkerRoundBlock(context.Background(), renderer, "s-empty", inject.WorkerRoundFrame{Ordinal: 1})
	contractcheck.FailErr(t, "RenderWorkerRoundBlock empty", err)
	if emptyRound.Header != "" || emptyRound.Messages != "" {
		t.Fatalf("expected empty round block when no brief or instructions exist, got %+v", emptyRound)
	}

	noCeiling := renderCoordinatorTripartiteForRunContext(t, api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild}, "Inspect repo", nil, surface.SurfaceImplementDispatch)
	if strings.Contains(noCeiling, "[host:coordinator-spend-soft-stop]") {
		t.Fatal("unarmed spend ceiling rendered soft-stop banner")
	}

	archived := contractcheck.ReadRepoFile(t, root, "lycaon/config/packs/painted-wolf/security-survey/archive/security-survey/2.0.0/workflow.yaml")
	if strings.TrimSpace(archived) == "" {
		t.Fatal("archived workflow version missing")
	}
}
