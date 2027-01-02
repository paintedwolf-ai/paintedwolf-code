//go:build !race

package contract

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolsurface"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/test/contract/internal/catalogfixture"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
)

// TestRenderedStockCopyNeverNamesFullyRetiredTools walks the stock render
// matrix — coordinator surfaces, worker personas, and kicks — and fails when
// rendered copy presents a fully retired tool name as a call.
func TestRenderedStockCopyNeverNamesFullyRetiredTools(t *testing.T) {
	retired := retiredToolMention(t)
	folderless, err := hoststate.FolderlessSurfaces()
	contractcheck.FailErr(t, "folderless surfaces", err)

	for _, rootCount := range []int{0, 1, 2} {
		plans, err := surface.CompileToolPlans(rootCount)
		contractcheck.FailErr(t, "compile tool plans", err)
		for id := range plans {
			if rootCount == 0 && !slices.Contains(folderless, id) {
				continue
			}
			t.Run(fmt.Sprintf("coordinator/%s/%d-roots", id, rootCount), func(t *testing.T) {
				checkBannedMention(t, retired,
					fmt.Sprintf("coordinator surface %s at %d roots", id, rootCount),
					renderCoordinatorTripartiteAtRootCount(t, rootCount, id))
			})
		}
	}

	eff := extpackstest.StockCatalog(t)
	agents, err := agentdef.LoadEffectiveWithCatalog(eff)
	contractcheck.FailErr(t, "load agents", err)
	personaEngine := contractPersonaEngine(t)
	for _, agent := range agents {
		if agent.ID == "coordinator" {
			continue
		}
		t.Run("persona/"+agent.ID, func(t *testing.T) {
			reader, err := prompts.DeclaredReader(eff, agent.ID)
			contractcheck.FailErr(t, "DeclaredReader "+agent.ID, err)
			corpus, err := prompts.RenderPersona(context.Background(), personaEngine, agent.ID, reader, nil)
			contractcheck.FailErr(t, "render persona", err)
			checkBannedMention(t, retired, "persona "+agent.ID, corpus)
		})
	}

	kickEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	plans, err := surface.CompileToolPlans(1)
	contractcheck.FailErr(t, "compile tool plans", err)
	_, profiles := promptNameCatalog(t)
	bindings := catalogfixture.LoadInformBindings(t)
	for _, binding := range bindings.AllInform() {
		if binding == nil || !binding.IsInform() {
			continue
		}
		if binding.HintCode != "" {
			t.Run("hint/"+binding.Render, func(t *testing.T) {
				text, found := bindings.RenderHint(binding.HintCode)
				if !found {
					t.Fatalf("missing hint %s", binding.HintCode)
				}
				checkBannedMention(t, retired, "hint "+binding.HintCode, text)
			})
			continue
		}
		if strings.HasPrefix(binding.Render, "worker-") {
			for _, profile := range profiles {
				if !slices.Contains(profile.RecordWriteOperations, "deliveries.insert") {
					continue
				}
				t.Run("kick/"+binding.Render+"/"+profile.ID, func(t *testing.T) {
					var reachable []string
					for name, enabled := range profile.Tools {
						if enabled {
							reachable = append(reachable, name)
						}
					}
					reader, err := prompts.NewReader(prompts.HostFacts{
						Profiles:    []sandbox.ToolProfile{profile},
						RootCount:   1,
						WebSearch:   true,
						SessionMode: "agent",
					}, prompts.TurnProjection{
						ProfileID: profile.ID,
						Plan:      toolsurface.Compile(reachable, nil),
						Offered:   reachable,
					})
					contractcheck.FailErr(t, "new reader", err)
					corpus, err := kickEngine.RenderKick(context.Background(), reader, binding.Render, promptrender.KickFixture())
					contractcheck.FailErr(t, "render kick", err)
					checkBannedMention(t, retired, fmt.Sprintf("kick %s for %s", binding.Render, profile.ID), corpus)
				})
			}
			continue
		}
		if !strings.HasPrefix(binding.Render, "coordinator-") {
			continue
		}
		for id := range plans {
			t.Run("kick/"+binding.Render+"/"+id, func(t *testing.T) {
				reader := coordinatorTestReader(t, id, 1)
				data := promptrender.KickFixture()
				delete(data, "tools")
				prompts.MergeCoordinatorKickVarsForTools(data, reader)
				corpus, err := kickEngine.RenderKick(context.Background(), reader, binding.Render, data)
				contractcheck.FailErr(t, "render kick", err)
				checkBannedMention(t, retired, fmt.Sprintf("kick %s on %s", binding.Render, id), corpus)
			})
		}
	}
}

// Phase guidance opens on the surface its workflow declares, so the retired
// ban checks each phase kick there too.
func TestRenderedPhaseKicksNeverNameFullyRetiredTools(t *testing.T) {
	retired := retiredToolMention(t)
	root := contractcheck.RepoRoot(t)
	files, err := filepath.Glob(filepath.Join(root, "lycaon/config/packs/painted-wolf/*/workflows/*/workflow.yaml"))
	contractcheck.FailErr(t, "list workflows", err)
	if len(files) == 0 {
		t.Fatal("no stock workflows")
	}
	kickEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	plans, err := surface.CompileToolPlans(1)
	contractcheck.FailErr(t, "compile tool plans", err)
	checked := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		contractcheck.FailErr(t, "read workflow", err)
		manifest, err := workflowdef.ParseManifestYAML(raw)
		contractcheck.FailErr(t, "parse workflow manifest "+file, err)
		var workflow workflowPhaseBindings
		contractcheck.FailErr(t, "decode workflow", yaml.Unmarshal(raw, &workflow))
		for _, inject := range workflow.Injects {
			if inject.On != "phase.entered" {
				continue
			}
			binding, err := workflowdef.ResolveSurfaceBinding(manifest, inject.Selector.Phase, manifest.ID)
			contractcheck.FailErr(t, "resolve surface binding for "+manifest.ID+"/"+inject.Selector.Phase, err)
			id := binding.CoordinatorSurface
			if _, planKnown := plans[id]; !planKnown {
				continue
			}
			checked++
			t.Run(filepath.Base(filepath.Dir(file))+"/"+inject.Selector.Phase, func(t *testing.T) {
				reader := coordinatorTestReader(t, id, 1)
				data := promptrender.KickFixture()
				prompts.MergeCoordinatorKickVarsForTools(data, reader)
				corpus, err := kickEngine.RenderKick(context.Background(), reader, inject.Render, data)
				contractcheck.FailErr(t, "render kick", err)
				checkBannedMention(t, retired, fmt.Sprintf("phase kick %s on %s", inject.Render, id), corpus)
			})
		}
	}
	if checked == 0 {
		t.Fatal("no phase kicks were checked")
	}
}

func TestRenderedSkillsAndHintsNeverNameFullyRetiredTools(t *testing.T) {
	retired := retiredToolMention(t)
	stock, err := promptrender.LoadStock(t.Context())
	contractcheck.FailErr(t, "load the stock catalog", err)
	renders, err := promptrender.RenderStockSkills(stock)
	contractcheck.FailErr(t, "render the stock skills", err)
	seenText := map[string]bool{}
	for _, sr := range renders {
		for _, part := range sr.Parts {
			key := part.Label + "\x00" + part.Text
			if seenText[key] {
				continue
			}
			seenText[key] = true
			checkBannedMention(t, retired, fmt.Sprintf("skill %s for %s", part.Label, sr.Reader), part.Text)
		}
	}
	hints, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load hint config", err)
	for code, entry := range hints.HintCodes {
		for _, text := range []string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead} {
			checkBannedMention(t, retired, "hint "+code, text)
		}
	}
}
