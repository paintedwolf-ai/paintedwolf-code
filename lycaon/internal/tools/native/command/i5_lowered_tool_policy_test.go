package command_test

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// loweredPolicyForms place one program in each grammar position the
// dispatcher reaches: simple, pipeline, list, subshell, command substitution,
// conditional, loop and function body.
var loweredPolicyForms = []string{
	"%s",
	"echo ok | %s",
	"true && %s",
	"( %s )",
	`echo "$(%s)"`,
	"if true; then %s; fi",
	"for _ in 1; do %s; done",
	"f() { %s; }; f",
}

// TestI5LoweredToolPolicyOneCardProperty drives real command calls through the
// dispatcher for every cataloged native program. Tool policy on the identity a
// program runs as, on the command entry, or on both, with or without a declared
// capability, raises at most one card for the call; a deny on a reached
// identity refuses before any card and before that operation runs.
func TestI5LoweredToolPolicyOneCardProperty(t *testing.T) {
	seed := int64(20261207)
	if raw := strings.TrimSpace(os.Getenv("I5_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		testutil.FailErr(t, "parse I5_SEED", err)
		seed = parsed
	}
	rng := rand.New(rand.NewSource(seed))
	programs, err := commandprogram.CatalogNativePrograms()
	testutil.FailErr(t, "catalog native programs", err)
	var identities []string
	seen := map[string]bool{}
	for _, p := range programs {
		if !seen[p.Tool] {
			seen[p.Tool] = true
			identities = append(identities, p.Tool)
		}
	}

	for i, prog := range programs {
		if prog.Tool == "command" {
			continue
		}
		form := loweredPolicyForms[rng.Intn(len(loweredPolicyForms))]
		effect := settings.ApprovalEffectAsk
		if rng.Intn(3) == 0 {
			effect = settings.ApprovalEffectDeny
		}
		var patterns []string
		switch rng.Intn(4) {
		case 0:
			patterns = []string{"command"}
		case 1:
			patterns = []string{"command", prog.Tool}
		default:
			patterns = []string{prog.Tool}
		}
		rules := make([]settings.ApprovalRule, 0, len(patterns))
		for _, p := range patterns {
			rules = append(rules, settings.ApprovalRule{Category: settings.ApprovalCategoryTool, Pattern: p, Effect: effect})
		}
		d := loweredPolicyDraw{index: i, seed: seed, prog: prog, form: form, effect: effect,
			patterns: patterns, rules: rules, identities: identities, directIP: rng.Intn(2) == 0}
		// Each draw is a subtest so its fixture and database close with it.
		t.Run(fmt.Sprintf("%d-%s", i, prog.Command), d.run)
	}
}

type loweredPolicyDraw struct {
	index      int
	seed       int64
	prog       commandprogram.CatalogNativeProgram
	form       string
	effect     settings.ApprovalEffect
	patterns   []string
	rules      []settings.ApprovalRule
	identities []string
	directIP   bool
}

func (d loweredPolicyDraw) run(t *testing.T) {
	if d.directIP {
		t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	} else {
		t.Setenv("LYCAON_SANDBOX_NETWORK", "deny")
	}
	af, mgr := newPipelineApprovalFixtureWith(t, d.rules, d.identities)
	reached := stubNativeOwners(af)
	// Operands stay inside the project: a path reached only when a stage
	// runs is decided by the frame that resolves it, on its own path card.
	operand := filepath.Join(af.Dir, fmt.Sprintf("operand-%d", d.index))
	line := fmt.Sprintf(d.form, d.prog.Command+" "+operand)
	args := map[string]any{"command": line}
	if d.directIP {
		args["capability_request"] = map[string]any{"direct_ip": map[string]any{}}
	}
	_, invokeErr := af.Invoke(t, t.Context(), "command", args, func(ctx context.Context, callArgs map[string]any, tc tools.ToolContext) (string, error) {
		return af.Runtime.Executor.Invoke(ctx, "command", callArgs, tc)
	})

	draw := fmt.Sprintf("seed=%d program=%q tool=%s line=%q rules=%v effect=%s directIP=%v", d.seed, d.prog.Command, d.prog.Tool, line, d.patterns, d.effect, d.directIP)
	cards := mgr.cardCount()
	if cards > 1 {
		t.Errorf("I5 VIOLATION %s: %d cards for one call (%s), err=%v", draw, cards, cardTitles(mgr), invokeErr)
	}
	if d.effect == settings.ApprovalEffectDeny && reached.count(d.prog.Tool) > 0 && containsPattern(d.patterns, d.prog.Tool) {
		t.Fatalf("%s: denied identity %s ran", draw, d.prog.Tool)
	}
	if d.effect == settings.ApprovalEffectDeny && containsPattern(d.patterns, "command") {
		if invokeErr == nil || cards != 0 {
			t.Fatalf("%s: denied entry: err=%v cards=%d, want refusal with no card", draw, invokeErr, cards)
		}
	}
}

func containsPattern(patterns []string, want string) bool {
	for _, p := range patterns {
		if p == want {
			return true
		}
	}
	return false
}

func cardTitles(mgr *pipelineCheckpointMgr) string {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	titles := make([]string, 0, len(mgr.plans))
	for i, plan := range mgr.plans {
		items := make([]string, 0, len(plan.Subject.Targets))
		for _, target := range plan.Subject.Targets {
			items = append(items, fmt.Sprintf("%s:%v", target.Kind, target.Details["tool"]))
		}
		tool := ""
		if action := mgr.requests[i].ProposedAction; action != nil {
			tool = action.Invocation.Tool
		}
		var cited []string
		if decision := mgr.requests[i].Decision; decision != nil {
			for _, fact := range decision.Cited {
				cited = append(cited, fact.Key+"="+fact.Value)
			}
		}
		titles = append(titles, fmt.Sprintf("%q tool=%s items=%v cited=%v", plan.Subject.Title, tool, items, cited))
	}
	return strings.Join(titles, " | ")
}

type reachedNatives struct {
	mu    sync.Mutex
	tools map[string]int
}

func (r *reachedNatives) count(tool string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools[tool]
}

// stubNativeOwners keeps every native owner's real binding and review and
// replaces only its effect, so admission is exercised without side effects.
func stubNativeOwners(af *askComposedFixture) *reachedNatives {
	reached := &reachedNatives{tools: map[string]int{}}
	inner := af.Runtime.Owners
	af.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := inner(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		for name, op := range owners.Natives {
			op := op
			prepare := op.Prepare
			if prepare == nil {
				continue
			}
			op.Prepare = func(ctx context.Context, p *projectpaths.ProgramPaths, d commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
				prepared, err := prepare(ctx, p, d, req)
				if err != nil || prepared.Invoke == nil {
					return prepared, err
				}
				tool := prepared.Tool
				if tool == "" {
					tool = op.Tool
				}
				prepared.Invoke = func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					reached.mu.Lock()
					reached.tools[tool]++
					reached.mu.Unlock()
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.NoEffect}, nil
				}
				return prepared, nil
			}
			owners.Natives[name] = op
		}
		return owners, nil
	}
	return reached
}
