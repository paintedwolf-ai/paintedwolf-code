package promptloop

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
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

type decodedWireTool struct {
	Name        string
	Description string
	Schema      map[string]any
}

func decodeOpenAIWireTools(t *testing.T, raw []byte) []decodedWireTool {
	t.Helper()
	var wire []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
		} `json:"function"`
	}
	testutil.FailErr(t, "unmarshal openaicompat wire tools", json.Unmarshal(raw, &wire))
	out := make([]decodedWireTool, len(wire))
	for i, w := range wire {
		out[i] = decodedWireTool{
			Name:        w.Function.Name,
			Description: w.Function.Description,
			Schema:      w.Function.Parameters,
		}
	}
	return out
}

func decodeAnthropicWireTools(t *testing.T, raw []byte) []decodedWireTool {
	t.Helper()
	var wire []struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		InputSchema map[string]any `json:"input_schema"`
	}
	testutil.FailErr(t, "unmarshal anthropic wire tools", json.Unmarshal(raw, &wire))
	out := make([]decodedWireTool, len(wire))
	for i, w := range wire {
		out[i] = decodedWireTool{
			Name:        w.Name,
			Description: w.Description,
			Schema:      w.InputSchema,
		}
	}
	return out
}

func assertPythonRuntimeSelectorSchema(t *testing.T, provider, toolName string, schema map[string]any, commandRequired bool) {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("%s %s schema missing properties object: %#v", provider, toolName, schema)
	}
	if _, hasCmd := props["command"]; !hasCmd {
		t.Fatalf("%s %s schema missing properties.command", provider, toolName)
	}
	pyRuntime, ok := props["python_runtime"].(map[string]any)
	if !ok {
		t.Fatalf("%s %s schema missing properties.python_runtime", provider, toolName)
	}
	if gotType, _ := pyRuntime["type"].(string); gotType != "string" {
		t.Fatalf("%s %s properties.python_runtime.type = %q, want string", provider, toolName, gotType)
	}
	if gotDefault, _ := pyRuntime["default"].(string); gotDefault != "auto" {
		t.Fatalf("%s %s properties.python_runtime.default = %q, want auto", provider, toolName, gotDefault)
	}
	rawEnum, ok := pyRuntime["enum"].([]any)
	if !ok {
		t.Fatalf("%s %s properties.python_runtime.enum missing or not array: %#v", provider, toolName, pyRuntime["enum"])
	}
	enumVals := make([]string, len(rawEnum))
	for i, v := range rawEnum {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("%s %s properties.python_runtime.enum[%d] = %#v, want string", provider, toolName, i, v)
		}
		enumVals[i] = s
	}
	wantEnum := []string{"auto", "bundled", "path"}
	if !slices.Equal(enumVals, wantEnum) {
		t.Fatalf("%s %s properties.python_runtime.enum = %v, want %v", provider, toolName, enumVals, wantEnum)
	}
	var reqNames []string
	if rawReq, ok := schema["required"].([]any); ok {
		for _, v := range rawReq {
			if s, ok := v.(string); ok {
				reqNames = append(reqNames, s)
			}
		}
	}
	if commandRequired && !slices.Contains(reqNames, "command") {
		t.Fatalf("%s %s schema required = %v, must include command", provider, toolName, reqNames)
	}
	if slices.Contains(reqNames, "python_runtime") {
		t.Fatalf("%s %s schema required = %v, python_runtime must be optional", provider, toolName, reqNames)
	}
}

func findAndVerifyCommandAndVerifyWireTools(t *testing.T, provider string, list []decodedWireTool) (cmdTool decodedWireTool, hasVerify bool) {
	t.Helper()
	var cmd *decodedWireTool
	var verifyTool *decodedWireTool
	for i := range list {
		switch list[i].Name {
		case "python":
			t.Fatalf("%s wire tools must not offer standalone python tool", provider)
		case "command":
			cmd = &list[i]
		case "verify":
			verifyTool = &list[i]
		}
	}
	if cmd == nil {
		t.Fatalf("%s wire tools missing command entry", provider)
	}
	assertPythonRuntimeSelectorSchema(t, provider, "command", cmd.Schema, true)
	if verifyTool != nil {
		assertPythonRuntimeSelectorSchema(t, provider, "verify", verifyTool.Schema, false)
	}
	return *cmd, verifyTool != nil
}

func TestProductionRequestBuildersSerializeCommandPythonOffersAcrossTransitions(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "LoadToolProfilesWithCatalog", err)
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "toolschema.LoadBundled", err)

	loadProfileSurfaceMetas := func(t *testing.T, profileID string) []tools.ToolMeta {
		t.Helper()
		declared, err := prompts.DeclaredReader(eff, profileID)
		testutil.FailErr(t, "DeclaredReader("+profileID+")", err)
		var out []tools.ToolMeta
		for _, name := range declared.Offered() {
			if name == "python" {
				t.Fatalf("production surface %q must not offer standalone python tool", profileID)
			}
			m, ok := schemas.ToolMeta(name)
			if !ok {
				continue
			}
			out = append(out, tools.ToolMeta{
				Name:               m.Name,
				Description:        m.Description,
				DescriptionEffects: m.DescriptionEffects,
				ArgsSchema:         m.ArgsSchema,
			})
		}
		if len(out) == 0 {
			t.Fatalf("production surface %q resolved zero tool schemas", profileID)
		}
		return out
	}

	serializeWire := func(t *testing.T, metas []tools.ToolMeta) (oai, ant []byte) {
		t.Helper()
		var marshalErr error
		oai, marshalErr = json.Marshal(openaicompat.ProjectTools(metas))
		testutil.FailErr(t, "marshal openaicompat tools", marshalErr)
		ant, marshalErr = json.Marshal(anthropicprovider.ProjectTools(metas))
		testutil.FailErr(t, "marshal anthropic tools", marshalErr)
		return oai, ant
	}

	scopes := []struct {
		name         string
		profileID    string
		expectVerify bool
		sess         *api.Session
	}{
		{
			name:         "coordinator",
			profileID:    prompts.CoordinatorProfileID,
			expectVerify: false,
			sess: &api.Session{
				ID:            "coord-offer-wire",
				AgentType:     prompts.CoordinatorProfileID,
				WorkspacePath: "/tmp/repo",
				Posture:       api.SessionPostureBuild,
			},
		},
		{
			name:         "worker",
			profileID:    "implement",
			expectVerify: true,
			sess: &api.Session{
				ID:              "worker-offer-wire",
				ParentSessionID: "coord-offer-wire",
				AgentType:       "implementer",
				WorkspacePath:   "/tmp/repo",
				Posture:         api.SessionPostureBuild,
			},
		},
	}

	verifiedVerifyCount := 0
	for _, sc := range scopes {
		t.Run(sc.name, func(t *testing.T) {
			var currentServices toolcontract.PythonServices
			fullSurfaceMetas := loadProfileSurfaceMetas(t, sc.profileID)
			offeredMetas := fullSurfaceMetas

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

			findTool := func(list []decodedWireTool, name string) (decodedWireTool, bool) {
				for _, entry := range list {
					if entry.Name == name {
						return entry, true
					}
				}
				return decodedWireTool{}, false
			}

			buildDecoded := func() (oaiTools, antTools []decodedWireTool) {
				turn, err := loop.Model.buildTurnRequest(t.Context(), sc.sess, sc.sess.ID, history, sc.profileID, 0, 10, false, &promptLoopTurnState{})
				testutil.FailErr(t, "buildTurnRequest", err)
				prep, err := loop.ProjectPreparation(t.Context(), sc.sess, history, history, frame)
				testutil.FailErr(t, "ProjectPreparation", err)
				turnOAI, turnAnt := serializeWire(t, turn.Req.Tools)
				prepOAI, prepAnt := serializeWire(t, prep.Tools)
				decTurnOAI := decodeOpenAIWireTools(t, turnOAI)
				decPrepOAI := decodeOpenAIWireTools(t, prepOAI)
				decTurnAnt := decodeAnthropicWireTools(t, turnAnt)
				decPrepAnt := decodeAnthropicWireTools(t, prepAnt)
				for _, provider := range []struct {
					name     string
					turnList []decodedWireTool
					prepList []decodedWireTool
				}{
					{"openaicompat", decTurnOAI, decPrepOAI},
					{"anthropic", decTurnAnt, decPrepAnt},
				} {
					if _, hasPy := findTool(provider.prepList, "python"); hasPy {
						t.Fatalf("%s ProjectPreparation must not offer standalone python tool", provider.name)
					}
					for _, toolName := range []string{"command", "verify"} {
						tEntry, tOK := findTool(provider.turnList, toolName)
						pEntry, pOK := findTool(provider.prepList, toolName)
						if tOK != pOK || (tOK && !reflect.DeepEqual(tEntry, pEntry)) {
							t.Fatalf("%s buildTurnRequest and ProjectPreparation diverged for %q:\nturn=%+v\nprep=%+v", provider.name, toolName, tEntry, pEntry)
						}
					}
				}
				return decTurnOAI, decTurnAnt
			}

			// 1. Cold (Runtime: false) baseline — verify decoded command & verify schemas, python_runtime selector, and no standalone python tool.
			currentServices = toolcontract.PythonServices{Runtime: false}
			oaiCold, antCold := buildDecoded()
			coldOAI, hasVerifyOAI := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiCold)
			coldAnt, hasVerifyAnt := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antCold)
			if hasVerifyOAI != hasVerifyAnt {
				t.Fatalf("verify offer parity mismatch: oai=%v ant=%v", hasVerifyOAI, hasVerifyAnt)
			}
			if sc.expectVerify && (!hasVerifyOAI || !hasVerifyAnt) {
				t.Fatalf("eligible production surface %q must offer verify on both providers (oai=%v ant=%v)", sc.profileID, hasVerifyOAI, hasVerifyAnt)
			}
			if hasVerifyOAI {
				verifiedVerifyCount++
			}
			if strings.Contains(coldOAI.Description, "alpha_pkg") || strings.Contains(coldAnt.Description, "alpha_pkg") {
				t.Fatalf("cold command description leaked imports: oai=%q", coldOAI.Description)
			}

			// 2. Warm A (Runtime: true, populated imports).
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-a",
				PublicImports: []string{"alpha_pkg", "beta.sub"},
			}
			oaiWarmA, antWarmA := buildDecoded()
			warmAOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiWarmA)
			warmAAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antWarmA)
			if !strings.Contains(warmAOAI.Description, "alpha_pkg") || !strings.Contains(warmAOAI.Description, "beta.sub") {
				t.Fatalf("warm A openaicompat command description missing imports: %q", warmAOAI.Description)
			}
			if !strings.Contains(warmAAnt.Description, "alpha_pkg") || !strings.Contains(warmAAnt.Description, "beta.sub") {
				t.Fatalf("warm A anthropic command description missing imports: %q", warmAAnt.Description)
			}

			// 3. Repeated warm A must not duplicate imports.
			oaiWarmARepeat, antWarmARepeat := buildDecoded()
			warmARepeatOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiWarmARepeat)
			warmARepeatAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antWarmARepeat)
			if warmAOAI.Description != warmARepeatOAI.Description || warmAAnt.Description != warmARepeatAnt.Description {
				t.Fatalf("repeated warm A drifted:\nfirst=%q\nsecond=%q", warmAOAI.Description, warmARepeatOAI.Description)
			}
			if strings.Count(warmARepeatOAI.Description, "alpha_pkg") != 1 || strings.Count(warmARepeatAnt.Description, "alpha_pkg") != 1 {
				t.Fatalf("repeated warm A duplicated alpha_pkg: oai=%q", warmARepeatOAI.Description)
			}

			// 4. Warm B (different image/imports) must replace without stale A imports.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-b",
				PublicImports: []string{"gamma_pkg"},
			}
			oaiWarmB, antWarmB := buildDecoded()
			warmBOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiWarmB)
			warmBAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antWarmB)
			if !strings.Contains(warmBOAI.Description, "gamma_pkg") || strings.Contains(warmBOAI.Description, "alpha_pkg") {
				t.Fatalf("warm B openaicompat command description stale or missing: %q", warmBOAI.Description)
			}
			if !strings.Contains(warmBAnt.Description, "gamma_pkg") || strings.Contains(warmBAnt.Description, "alpha_pkg") {
				t.Fatalf("warm B anthropic command description stale or missing: %q", warmBAnt.Description)
			}

			// 5. Hold Runtime: true and ImageID fixed while testing nil vs explicit empty []string{}.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-fixed",
				PublicImports: nil,
			}
			oaiFixedNil, antFixedNil := buildDecoded()
			fixedNilOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiFixedNil)
			fixedNilAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antFixedNil)

			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-fixed",
				PublicImports: []string{},
			}
			oaiFixedEmpty, antFixedEmpty := buildDecoded()
			fixedEmptyOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiFixedEmpty)
			fixedEmptyAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antFixedEmpty)

			if fixedNilOAI.Description == fixedEmptyOAI.Description || fixedNilAnt.Description == fixedEmptyAnt.Description {
				t.Fatalf("fixed Runtime=true/ImageID conflated nil and explicit empty imports:\nnil=%q\nempty=%q", fixedNilOAI.Description, fixedEmptyOAI.Description)
			}
			if fixedNilOAI.Description != coldOAI.Description || fixedNilAnt.Description != coldAnt.Description {
				t.Fatalf("fixed Runtime=true with nil imports unexpectedly altered command description:\nnil=%q\ncold=%q", fixedNilOAI.Description, coldOAI.Description)
			}

			// 6. Transition back to cold (Runtime: false) must return cleanly to baseline.
			currentServices = toolcontract.PythonServices{Runtime: false}
			oaiColdAgain, antColdAgain := buildDecoded()
			coldAgainOAI, _ := findAndVerifyCommandAndVerifyWireTools(t, "openaicompat", oaiColdAgain)
			coldAgainAnt, _ := findAndVerifyCommandAndVerifyWireTools(t, "anthropic", antColdAgain)
			if coldAgainOAI.Description != coldOAI.Description || coldAgainAnt.Description != coldAnt.Description {
				t.Fatalf("return to cold retained stale state:\nagain=%q\nbase=%q", coldAgainOAI.Description, coldOAI.Description)
			}

			// 7. Restricted surface (real production surface minus command) while Runtime: true must omit command & standalone python and leak no imports.
			currentServices = toolcontract.PythonServices{
				Runtime:       true,
				ImageID:       "img-a",
				PublicImports: []string{"alpha_pkg"},
			}
			restrictedMetas := make([]tools.ToolMeta, 0, len(fullSurfaceMetas))
			for _, m := range fullSurfaceMetas {
				if m.Name != "command" {
					restrictedMetas = append(restrictedMetas, m)
				}
			}
			offeredMetas = restrictedMetas
			oaiRestricted, antRestricted := buildDecoded()
			for _, pair := range []struct {
				provider string
				list     []decodedWireTool
			}{
				{"openaicompat", oaiRestricted},
				{"anthropic", antRestricted},
			} {
				for _, entry := range pair.list {
					if entry.Name == "command" || entry.Name == "python" {
						t.Fatalf("%s restricted offer unexpectedly included %q", pair.provider, entry.Name)
					}
					if strings.Contains(entry.Description, "alpha_pkg") {
						t.Fatalf("%s restricted tool %q leaked bundled Python imports: %q", pair.provider, entry.Name, entry.Description)
					}
				}
			}
		})
	}
	if verifiedVerifyCount == 0 {
		t.Fatal("expected at least one production surface (coordinator or implement) to offer verify and validate its python_runtime selector")
	}
}

type dynamicToolMetaPolicy struct {
	registryTestPolicy
	metas func() []tools.ToolMeta
}

func (p dynamicToolMetaPolicy) ListForPrompt(context.Context, *api.Session, string) []tools.ToolMeta {
	return append([]tools.ToolMeta(nil), p.metas()...)
}
