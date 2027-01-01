package contract

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func promptNameCatalog(t *testing.T) (*toolvocab.Catalog, []sandbox.ToolProfile) {
	t.Helper()
	eff := extpackstest.StockCatalog(t)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load tool profiles", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	contractcheck.FailErr(t, "load tool schemas", err)
	catalog, err := toolvocab.NewCatalog(schemas, profiles, toolvocab.Provenance{})
	contractcheck.FailErr(t, "toolvocab.NewCatalog", err)
	return catalog, profiles
}

func unreachableNames(t *testing.T, catalog *toolvocab.Catalog, corpus string, reader prompts.Reader) []string {
	t.Helper()
	return toolvocab.UnreachableNames(catalog, corpus, reader.Held())
}

func linesNaming(corpus string, names []string) string {
	var out []string
	for _, line := range strings.Split(corpus, "\n") {
		for _, name := range names {
			handle := strings.HasSuffix(name, "#") && strings.Contains(line, name)
			if handle || strings.Contains(line, "`"+name+"`") || strings.Contains(line, "`"+name+"(") {
				out = append(out, line)
				break
			}
		}
	}
	return strings.Join(out, "\n")
}

func buildStandingVarsForState(t *testing.T, baseSpawnVars map[string]any, st hoststate.CoordinatorState, reader prompts.Reader) map[string]any {
	t.Helper()
	occ := maps.Clone(baseSpawnVars)
	if len(st.Roots) > 0 {
		refs := make([]projectroot.RootRef, len(st.Roots))
		activeID := ""
		for i, r := range st.Roots {
			refs[i] = r.Ref
			if r.Ref.IsPrimary {
				activeID = r.Ref.ID
			}
		}
		prompts.MergeWorkspaceRootsVars(occ, refs, activeID)
	} else {
		prompts.MergeWorkspaceRootsVars(occ, nil, "")
	}
	transition := surface.ComputeModeTransition("", surfacecatalog.ExecutionMode(st.TurnProfile.SurfaceID), nil)
	contractcheck.FailErr(t, "MergeCoordinatorPromptVars", prompts.MergeCoordinatorPromptVars(st.TurnProfile.SurfaceID, prompts.ExecutionModePromptTransition{
		ExecutionModePrevious: transition.ExecutionModePrevious,
		ExecutionModeEntered:  transition.ExecutionModeEntered,
		ExecutionModeLeft:     transition.ExecutionModeLeft,
	}, "", occ))
	mergeReachableSkillRoster(t, occ, reader)
	contractcheck.FailErr(t, "MergeForTurn", capability.MergeForTurn(occ, reader, st.SpawnAllowlist))
	cleanOcc := make(map[string]any, len(occ))
	for k, v := range occ {
		if !prompts.IsDeclaredOrReservedReaderFact(k) {
			cleanOcc[k] = v
		}
	}
	vars, err := prompts.Vars(reader, cleanOcc)
	contractcheck.FailErr(t, "prompts.Vars", err)
	return vars
}

func unitIDsAndRefsForSelection(cat promptunit.Catalog, sel promptunit.Selection) ([]string, []string) {
	rendered := cat.Rendered(sel)
	var ids, refs []string
	for _, slot := range promptunit.Slots() {
		for _, u := range rendered[slot] {
			ids = append(ids, u.ID)
			refs = append(refs, u.Ref)
		}
	}
	return ids, refs
}

func renderStandingWithUnits(
	ctx context.Context,
	engine prompts.PromptTemplateEngine,
	unitCatalog promptunit.Catalog,
	profile surface.TurnProfile,
	sel promptunit.Selection,
	baseVars map[string]any,
) (string, error) {
	vars := maps.Clone(baseVars)
	blocks, err := prompts.RenderUnitSlots(ctx, prompts.UnitRendererFor(engine), unitCatalog, sel, vars)
	if err != nil {
		return "", err
	}
	prompts.MergeUnitVars(vars, blocks)
	var parts []string
	for _, ref := range append([]string{"agents/coordinator-core.md"}, modeTemplateRefs(profile)...) {
		if ref == "" {
			continue
		}
		chunk, rErr := engine.Render(ctx, ref, vars)
		if rErr != nil {
			return "", rErr
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if profile.SurfaceTemplate != "" {
		chunk, rErr := engine.Render(ctx, profile.SurfaceTemplate, vars)
		if rErr != nil {
			return "", rErr
		}
		if trimmed := strings.TrimSpace(chunk); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func checkCorpusAgainstAuthority(
	t *testing.T,
	catalog *toolvocab.Catalog,
	prunable *toolvocabtest.PrunableSchemaIndex,
	vocab *toolvocabtest.BacktickVocab,
	label, corpus string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
) error {
	t.Helper()
	violations := toolvocabtest.EvaluateClaimBlock(toolvocabtest.ClaimEvaluationContext{
		Catalog:           catalog,
		Prunable:          prunable,
		Vocab:             vocab,
		Self:              auth.ActorAuthority(),
		SessionMode:       mode,
		Posture:           posture,
		ResolveNamedAgent: resolveNamed,
	}, toolvocabtest.ClaimBlock{
		Label:   label,
		Subject: toolvocabtest.SubjectSelfNow(),
		Text:    corpus,
	})
	for _, v := range violations {
		t.Errorf("%s violation (`%s` at line %d): %s — %s", label, v.Claim, v.Line, v.Reason, linesNaming(corpus, []string{v.Claim}))
	}
	if len(violations) > 0 {
		return fmt.Errorf("%d violations on %s", len(violations), label)
	}
	return nil
}

// An Ask coordinator, which is not offered command, is told no command
// utilities.
func TestAskModeWithholdsCommandUtilities(t *testing.T) {
	eff := extpackstest.StockCatalog(t)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	contractcheck.FailErr(t, "load profiles", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	contractcheck.FailErr(t, "load schemas", err)
	catalog, err := toolvocab.NewCatalog(schemas, profiles, toolvocab.Provenance{})
	contractcheck.FailErr(t, "catalog", err)
	prunable, err := toolvocabtest.StockPrunableSchemaIndex()
	contractcheck.FailErr(t, "prunable", err)
	vocab, err := toolvocabtest.StockBacktickVocab()
	contractcheck.FailErr(t, "vocab", err)

	roEffects, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
	contractcheck.FailErr(t, "ro effects", err)
	narrowedProfiles := slices.Clone(profiles)
	for i := range narrowedProfiles {
		narrowedProfiles[i].CommandEffects &= roEffects
	}

	askMeta, ok := schemas.ToolMeta("ask_user")
	if !ok {
		t.Fatal("missing ask_user schema")
	}
	askMetas := promptloop.ProjectAskToolMetas([]tools.ToolMeta{{Name: "ask_user", ArgsSchema: askMeta.ArgsSchema}})

	plan := toolsurface.Compile([]string{"skills_read", "source_history", "ask_user"}, nil)
	reader, rErr := prompts.NewReader(prompts.HostFacts{
		SessionMode: string(api.SessionModeAsk),
		Profiles:    narrowedProfiles,
		Schemas:     schemas,
		RootCount:   1,
		HasGit:      true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "observe_investigate",
		Plan:      plan,
		Offered:   []string{"skills_read", "source_history", "ask_user"},
	})
	contractcheck.FailErr(t, "ask reader", rErr)
	evalCtx := toolvocabtest.ClaimEvaluationContext{
		Catalog:     catalog,
		Prunable:    prunable,
		Vocab:       vocab,
		Self:        toolvocabtest.AuthorityFromReaderAndMetas(reader, nil, askMetas),
		SessionMode: api.SessionModeAsk,
		Posture:     api.SessionPostureBuild,
	}
	if got := toolvocabtest.EvaluateClaimBlock(evalCtx, toolvocabtest.ClaimBlock{
		Label: "ask-valid", Subject: toolvocabtest.SubjectSelfNow(),
		Text: "Use `source_history` to inspect recorded changes and `ask_user(prompt=\"Clarify?\")` when needed.",
	}); len(got) > 0 {
		t.Fatalf("unexpected Ask violations: %+v", got)
	}
	for _, badUtility := range []string{"`cat -n FILE`", "`grep -n PAT FILE`", "`rg -n PAT`", "`sed -n '1,20p' FILE`"} {
		if got := toolvocabtest.EvaluateClaimBlock(evalCtx, toolvocabtest.ClaimBlock{
			Label: "ask-command-utility", Subject: toolvocabtest.SubjectSelfNow(),
			Text: "Inspect lines with " + badUtility + ".",
		}); len(got) == 0 {
			t.Fatalf("Ask authority without command admitted %s", badUtility)
		}
	}
}

type workflowPhaseBindings struct {
	Injects []struct {
		On       string `yaml:"on"`
		Render   string `yaml:"render"`
		Selector struct {
			Phase string `yaml:"phase"`
		} `yaml:"selector"`
	} `yaml:"injects"`
	Phases []struct {
		ID      string `yaml:"id"`
		Surface string `yaml:"coordinator_surface"`
	} `yaml:"phases"`
}
