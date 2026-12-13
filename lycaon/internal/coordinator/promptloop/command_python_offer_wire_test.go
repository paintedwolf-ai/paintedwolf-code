package promptloop

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/extpacks"
	anthropicprovider "github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProductionRequestBuildersSerializeCommandPythonOffersAcrossTransitions(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "LoadToolProfilesWithCatalog", err)
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "toolschema.LoadBundled", err)

	loadCatalogMeta := func(name string) tools.ToolMeta {
		t.Helper()
		m, ok := schemas.ToolMeta(name)
		if !ok {
			t.Fatalf("bundled catalog missing tool schema %q", name)
		}
		return tools.ToolMeta{
			Name:               m.Name,
			Description:        m.Description,
			DescriptionEffects: m.DescriptionEffects,
			ArgsSchema:         m.ArgsSchema,
		}
	}
	baseCommand := loadCatalogMeta("command")
	baseRead := loadCatalogMeta("read")

	serializeWire := func(t *testing.T, metas []tools.ToolMeta) (oai, ant []byte) {
		t.Helper()
		var err error
		oai, err = json.Marshal(openaicompat.ProjectTools(metas))
		testutil.FailErr(t, "marshal openaicompat tools", err)
		ant, err = json.Marshal(anthropicprovider.ProjectTools(metas))
		testutil.FailErr(t, "marshal anthropic tools", err)
		return oai, ant
	}

	scopes := []struct {
		name      string
		profileID string
		sess      *api.Session
	}{
		{
			name:      "coordinator",
			profileID: prompts.CoordinatorProfileID,
			sess: &api.Session{
				ID:            "coord-offer-wire",
				AgentType:     prompts.CoordinatorProfileID,
				WorkspacePath: "/tmp/repo",
				Posture:       api.SessionPostureBuild,
			},
		},
		{
			name:      "worker",
			profileID: "implement",
			sess: &api.Session{
				ID:              "worker-offer-wire",
				ParentSessionID: "coord-offer-wire",
				AgentType:       "implementer",
				WorkspacePath:   "/tmp/repo",
				Posture:         api.SessionPostureBuild,
			},
		},
	}

	for _, sc := range scopes {
		t.Run(sc.name, func(t *testing.T) {
			var currentServices toolcontract.PythonServices
			offeredMetas := []tools.ToolMeta{baseCommand, baseRead}

			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					Policy: dynamicToolMetaPolicy{metas: func() []tools.ToolMeta { return offeredMetas }},
					HostFacts: func(context.Context, *api.Session) (prompts.HostFacts, error) {
						return prompts.HostFacts{
							Catalog:        eff,
							Profiles:       profiles,
							Schemas:        schemas,
							RootCount:      1,
							PythonServices: currentServices,
						}, nil
					},
					BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return history, nil
					},
					ContextSurfaceDeps: ContextSurfaceDeps{
						ToolProcedures: func(context.Context, *api.Session, prompts.Reader) (string, error) {
							return "", nil
						},
					},
				},
			})

			history := []api.Message{
				{Role: api.MessageRoleSystem, Content: "charter", ContextPinned: true},
				{Role: api.MessageRoleUser, Content: "inspect"},
			}
			frame := inject.CoordinatorTurnFrame{}
			frame.Machine.ProfileID = sc.profileID

			buildBoth := func() (turnOAI, turnAnt, prepOAI, prepAnt []byte) {
				turn, err := loop.Model.buildTurnRequest(t.Context(), sc.sess, sc.sess.ID, history, sc.profileID, 0, 10, false, &promptLoopTurnState{})
				testutil.FailErr(t, "buildTurnRequest", err)
				prep, err := loop.ProjectPreparation(t.Context(), sc.sess, history, history, frame)
				testutil.FailErr(t, "ProjectPreparation", err)
				turnOAI, turnAnt = serializeWire(t, turn.Req.Tools)
				prepOAI, prepAnt = serializeWire(t, prep.Tools)
				if !bytes.Equal(turnOAI, prepOAI) || !bytes.Equal(turnAnt, prepAnt) {
					t.Fatalf("buildTurnRequest and ProjectPreparation diverged:\nturnOAI=%s\nprepOAI=%s", turnOAI, prepOAI)
				}
				return turnOAI, turnAnt, prepOAI, prepAnt
			}

			// 1. Cold (Runtime: false) baseline — verify real catalog command schema & python_runtime selector are serialized.
			currentServices = toolcontract.PythonServices{Runtime: false}
			coldOAI, coldAnt, _, _ := buildBoth()
			if !bytes.Contains(coldOAI, []byte(`"python_runtime"`)) || !bytes.Contains(coldAnt, []byte(`"python_runtime"`)) {
				t.Fatalf("serialized wire tools missing real catalog command python_runtime selector: oai=%s", coldOAI)
			}
			if bytes.Contains(coldOAI, []byte("alpha_pkg")) || bytes.Contains(coldAnt, []byte("alpha_pkg")) {
				t.Fatalf("cold offer leaked imports: oai=%s", coldOAI)
			}

			// 2. Warm A (Runtime: true, populated imports).
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-a",
				PublicImports: []string{"alpha_pkg", "beta.sub"},
			}
			warmAOAI, warmAAnt, _, _ := buildBoth()
			if !bytes.Contains(warmAOAI, []byte("alpha_pkg")) || !bytes.Contains(warmAOAI, []byte("beta.sub")) {
				t.Fatalf("warm A openaicompat offer missing imports: %s", warmAOAI)
			}
			if !bytes.Contains(warmAAnt, []byte("alpha_pkg")) || !bytes.Contains(warmAAnt, []byte("beta.sub")) {
				t.Fatalf("warm A anthropic offer missing imports: %s", warmAAnt)
			}

			// 3. Repeated warm A must not duplicate imports.
			warmARepeatOAI, warmARepeatAnt, _, _ := buildBoth()
			if !bytes.Equal(warmAOAI, warmARepeatOAI) || !bytes.Equal(warmAAnt, warmARepeatAnt) {
				t.Fatalf("repeated warm A duplicated or drifted:\nfirst=%s\nsecond=%s", warmAOAI, warmARepeatOAI)
			}
			if bytes.Count(warmARepeatOAI, []byte("alpha_pkg")) != 1 || bytes.Count(warmARepeatAnt, []byte("alpha_pkg")) != 1 {
				t.Fatalf("repeated warm A duplicated alpha_pkg: oai=%s", warmARepeatOAI)
			}

			// 4. Warm B (different image/imports) must replace without stale A imports.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-b",
				PublicImports: []string{"gamma_pkg"},
			}
			warmBOAI, warmBAnt, _, _ := buildBoth()
			if !bytes.Contains(warmBOAI, []byte("gamma_pkg")) || bytes.Contains(warmBOAI, []byte("alpha_pkg")) {
				t.Fatalf("warm B openaicompat offer stale or missing: %s", warmBOAI)
			}
			if !bytes.Contains(warmBAnt, []byte("gamma_pkg")) || bytes.Contains(warmBAnt, []byte("alpha_pkg")) {
				t.Fatalf("warm B anthropic offer stale or missing: %s", warmBAnt)
			}

			// 5. Hold Runtime: true and ImageID fixed while testing nil vs explicit empty []string{}.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-fixed",
				PublicImports: nil,
			}
			fixedNilOAI, fixedNilAnt, _, _ := buildBoth()

			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-fixed",
				PublicImports: []string{},
			}
			fixedEmptyOAI, fixedEmptyAnt, _, _ := buildBoth()

			if bytes.Equal(fixedNilOAI, fixedEmptyOAI) || bytes.Equal(fixedNilAnt, fixedEmptyAnt) {
				t.Fatalf("fixed Runtime=true/ImageID conflated nil and explicit empty imports:\nnil=%s\nempty=%s", fixedNilOAI, fixedEmptyOAI)
			}
			if !bytes.Equal(fixedNilOAI, coldOAI) || !bytes.Equal(fixedNilAnt, coldAnt) {
				t.Fatalf("fixed Runtime=true with nil imports unexpectedly altered command description:\nnil=%s\ncold=%s", fixedNilOAI, coldOAI)
			}

			// 6. Transition back to cold (Runtime: false) must return cleanly to baseline.
			currentServices = toolcontract.PythonServices{Runtime: false}
			coldAgainOAI, coldAgainAnt, _, _ := buildBoth()
			if !bytes.Equal(coldAgainOAI, coldOAI) || !bytes.Equal(coldAgainAnt, coldAnt) {
				t.Fatalf("return to cold retained stale state:\nagain=%s\nbase=%s", coldAgainOAI, coldOAI)
			}

			// 7. Restricted surface (no command offered) while Runtime: true must not emit command or imports.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-a",
				PublicImports: []string{"alpha_pkg"},
			}
			offeredMetas = []tools.ToolMeta{baseRead}
			restrictedOAI, restrictedAnt, _, _ := buildBoth()
			if bytes.Contains(restrictedOAI, []byte("alpha_pkg")) || bytes.Contains(restrictedAnt, []byte("alpha_pkg")) {
				t.Fatalf("restricted offer without command leaked imports: oai=%s", restrictedOAI)
			}
		})
	}
}

type dynamicToolMetaPolicy struct {
	registryTestPolicy
	metas func() []tools.ToolMeta
}

func (p dynamicToolMetaPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return append([]tools.ToolMeta(nil), p.metas()...)
}
