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

type commandPythonOfferWireScope struct {
	name         string
	profileID    string
	expectVerify bool
	sess         *api.Session
}

type commandPythonOfferWireHarness struct {
	t                *testing.T
	scope            commandPythonOfferWireScope
	loop             *PromptLoop
	history          []api.Message
	frame            inject.CoordinatorTurnFrame
	fullSurfaceMetas []tools.ToolMeta
	offeredMetas     []tools.ToolMeta
	currentServices  toolcontract.PythonServices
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

func loadProfileSurfaceMetas(t *testing.T, profiles []sandbox.ToolProfile, schemas *toolschema.Config, profileID string) []tools.ToolMeta {
	t.Helper()
	var matched *sandbox.ToolProfile
	for i := range profiles {
		if profiles[i].ID == profileID {
			matched = &profiles[i]
			break
		}
	}
	if matched == nil {
		t.Fatalf("production tool profile %q not found", profileID)
	}
	if matched.ToolAllowed("python") {
		t.Fatalf("production surface %q must not offer standalone python tool", profileID)
	}
	names := make([]string, 0, len(schemas.Tools))
	for name := range schemas.Tools {
		if !matched.ToolAllowed(name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	var out []tools.ToolMeta
	for _, name := range names {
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

func newCommandPythonOfferWireHarness(
	t *testing.T,
	eff *extpacks.EffectiveCatalog,
	profiles []sandbox.ToolProfile,
	schemas *toolschema.Config,
	scope commandPythonOfferWireScope,
) *commandPythonOfferWireHarness {
	t.Helper()
	fullSurfaceMetas := loadProfileSurfaceMetas(t, profiles, schemas, scope.profileID)
	h := &commandPythonOfferWireHarness{
		t:                t,
		scope:            scope,
		fullSurfaceMetas: fullSurfaceMetas,
		offeredMetas:     fullSurfaceMetas,
		history: []api.Message{
			{Role: api.MessageRoleSystem, Content: "charter", ContextPinned: true},
			{Role: api.MessageRoleUser, Content: "inspect"},
		},
	}
	h.frame.Machine.ProfileID = scope.profileID
	h.loop = NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: dynamicToolMetaPolicy{metas: func() []tools.ToolMeta { return h.offeredMetas }},
			HostFacts: func(context.Context, *api.Session) (prompts.HostFacts, error) {
				return prompts.HostFacts{
					Catalog:        eff,
					Profiles:       profiles,
					Schemas:        schemas,
					RootCount:      1,
					PythonServices: h.currentServices,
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
	return h
}

func findDecodedWireTool(list []decodedWireTool, name string) (decodedWireTool, bool) {
	for _, entry := range list {
		if entry.Name == name {
			return entry, true
		}
	}
	return decodedWireTool{}, false
}

func (h *commandPythonOfferWireHarness) buildDecoded() (oaiTools, antTools []decodedWireTool) {
	h.t.Helper()
	turn, err := h.loop.Model.buildTurnRequest(h.t.Context(), h.scope.sess, h.scope.sess.ID, h.history, h.scope.profileID, 0, 10, false, &promptLoopTurnState{})
	testutil.FailErr(h.t, "buildTurnRequest", err)
	prep, err := h.loop.ProjectPreparation(h.t.Context(), h.scope.sess, h.history, h.history, h.frame)
	testutil.FailErr(h.t, "ProjectPreparation", err)

	serialize := func(metas []tools.ToolMeta) ([]decodedWireTool, []decodedWireTool) {
		oai, marshalErr := json.Marshal(openaicompat.ProjectTools(metas))
		testutil.FailErr(h.t, "marshal openaicompat tools", marshalErr)
		ant, marshalErr := json.Marshal(anthropicprovider.ProjectTools(metas))
		testutil.FailErr(h.t, "marshal anthropic tools", marshalErr)
		return decodeOpenAIWireTools(h.t, oai), decodeAnthropicWireTools(h.t, ant)
	}
	decTurnOAI, decTurnAnt := serialize(turn.Req.Tools)
	decPrepOAI, decPrepAnt := serialize(prep.Tools)

	for _, provider := range []struct {
		name     string
		turnList []decodedWireTool
		prepList []decodedWireTool
	}{
		{"openaicompat", decTurnOAI, decPrepOAI},
		{"anthropic", decTurnAnt, decPrepAnt},
	} {
		if _, hasPy := findDecodedWireTool(provider.prepList, "python"); hasPy {
			h.t.Fatalf("%s ProjectPreparation must not offer standalone python tool", provider.name)
		}
		for _, toolName := range []string{"command", "verify"} {
			tEntry, tOK := findDecodedWireTool(provider.turnList, toolName)
			pEntry, pOK := findDecodedWireTool(provider.prepList, toolName)
			if tOK != pOK || (tOK && !reflect.DeepEqual(tEntry, pEntry)) {
				h.t.Fatalf("%s buildTurnRequest and ProjectPreparation diverged for %q:\nturn=%+v\nprep=%+v", provider.name, toolName, tEntry, pEntry)
			}
		}
	}
	return decTurnOAI, decTurnAnt
}

func (h *commandPythonOfferWireHarness) verifyColdWarmTransitions(coldOAI, coldAnt decodedWireTool) {
	h.t.Helper()
	h.currentServices = toolcontract.PythonServices{
		Runtime:       true,
		ImageID:       "img-a",
		PublicImports: []string{"alpha_pkg", "beta.sub"},
	}
	oaiWarmA, antWarmA := h.buildDecoded()
	warmAOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiWarmA)
	warmAAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antWarmA)
	if !strings.Contains(warmAOAI.Description, "alpha_pkg") || !strings.Contains(warmAOAI.Description, "beta.sub") {
		h.t.Fatalf("warm A openaicompat command description missing imports: %q", warmAOAI.Description)
	}
	if !strings.Contains(warmAAnt.Description, "alpha_pkg") || !strings.Contains(warmAAnt.Description, "beta.sub") {
		h.t.Fatalf("warm A anthropic command description missing imports: %q", warmAAnt.Description)
	}

	oaiWarmARepeat, antWarmARepeat := h.buildDecoded()
	warmARepeatOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiWarmARepeat)
	warmARepeatAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antWarmARepeat)
	if warmAOAI.Description != warmARepeatOAI.Description || warmAAnt.Description != warmARepeatAnt.Description {
		h.t.Fatalf("repeated warm A drifted:\nfirst=%q\nsecond=%q", warmAOAI.Description, warmARepeatOAI.Description)
	}
	if strings.Count(warmARepeatOAI.Description, "alpha_pkg") != 1 || strings.Count(warmARepeatAnt.Description, "alpha_pkg") != 1 {
		h.t.Fatalf("repeated warm A duplicated alpha_pkg: oai=%q", warmARepeatOAI.Description)
	}

	h.currentServices = toolcontract.PythonServices{
		Runtime:       true,
		ImageID:       "img-b",
		PublicImports: []string{"gamma_pkg"},
	}
	oaiWarmB, antWarmB := h.buildDecoded()
	warmBOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiWarmB)
	warmBAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antWarmB)
	if !strings.Contains(warmBOAI.Description, "gamma_pkg") || strings.Contains(warmBOAI.Description, "alpha_pkg") {
		h.t.Fatalf("warm B openaicompat command description stale or missing: %q", warmBOAI.Description)
	}
	if !strings.Contains(warmBAnt.Description, "gamma_pkg") || strings.Contains(warmBAnt.Description, "alpha_pkg") {
		h.t.Fatalf("warm B anthropic command description stale or missing: %q", warmBAnt.Description)
	}

	h.currentServices = toolcontract.PythonServices{Runtime: false}
	oaiColdAgain, antColdAgain := h.buildDecoded()
	coldAgainOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiColdAgain)
	coldAgainAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antColdAgain)
	if coldAgainOAI.Description != coldOAI.Description || coldAgainAnt.Description != coldAnt.Description {
		h.t.Fatalf("return to cold retained stale state:\nagain=%q\nbase=%q", coldAgainOAI.Description, coldOAI.Description)
	}
}

func (h *commandPythonOfferWireHarness) verifyFixedRuntimeAndRestrictedTransitions(coldOAI, coldAnt decodedWireTool) {
	h.t.Helper()
	h.currentServices = toolcontract.PythonServices{
		Runtime:       true,
		ImageID:       "img-fixed",
		PublicImports: nil,
	}
	oaiFixedNil, antFixedNil := h.buildDecoded()
	fixedNilOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiFixedNil)
	fixedNilAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antFixedNil)

	h.currentServices = toolcontract.PythonServices{
		Runtime:       true,
		ImageID:       "img-fixed",
		PublicImports: []string{},
	}
	oaiFixedEmpty, antFixedEmpty := h.buildDecoded()
	fixedEmptyOAI, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "openaicompat", oaiFixedEmpty)
	fixedEmptyAnt, _ := findAndVerifyCommandAndVerifyWireTools(h.t, "anthropic", antFixedEmpty)

	if fixedNilOAI.Description == fixedEmptyOAI.Description || fixedNilAnt.Description == fixedEmptyAnt.Description {
		h.t.Fatalf("fixed Runtime=true/ImageID conflated nil and explicit empty imports:\nnil=%q\nempty=%q", fixedNilOAI.Description, fixedEmptyOAI.Description)
	}
	if fixedNilOAI.Description != coldOAI.Description || fixedNilAnt.Description != coldAnt.Description {
		h.t.Fatalf("fixed Runtime=true with nil imports unexpectedly altered command description:\nnil=%q\ncold=%q", fixedNilOAI.Description, coldOAI.Description)
	}

	h.currentServices = toolcontract.PythonServices{
		Runtime:       true,
		ImageID:       "img-a",
		PublicImports: []string{"alpha_pkg"},
	}
	restrictedMetas := make([]tools.ToolMeta, 0, len(h.fullSurfaceMetas))
	for _, m := range h.fullSurfaceMetas {
		if m.Name != "command" {
			restrictedMetas = append(restrictedMetas, m)
		}
	}
	h.offeredMetas = restrictedMetas
	oaiRestricted, antRestricted := h.buildDecoded()
	for _, pair := range []struct {
		provider string
		list     []decodedWireTool
	}{
		{"openaicompat", oaiRestricted},
		{"anthropic", antRestricted},
	} {
		for _, entry := range pair.list {
			if entry.Name == "command" || entry.Name == "python" {
				h.t.Fatalf("%s restricted offer unexpectedly included %q", pair.provider, entry.Name)
			}
			if strings.Contains(entry.Description, "alpha_pkg") {
				h.t.Fatalf("%s restricted tool %q leaked bundled Python imports: %q", pair.provider, entry.Name, entry.Description)
			}
		}
	}
}

func TestProductionRequestBuildersSerializeCommandPythonOffersAcrossTransitions(t *testing.T) {
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "LoadToolProfilesWithCatalog", err)
	schemas, err := toolschema.LoadBundled()
	testutil.FailErr(t, "toolschema.LoadBundled", err)

	scopes := []commandPythonOfferWireScope{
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
			h := newCommandPythonOfferWireHarness(t, eff, profiles, schemas, sc)
			h.currentServices = toolcontract.PythonServices{Runtime: false}
			oaiCold, antCold := h.buildDecoded()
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
			h.verifyColdWarmTransitions(coldOAI, coldAnt)
			h.verifyFixedRuntimeAndRestrictedTransitions(coldOAI, coldAnt)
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
