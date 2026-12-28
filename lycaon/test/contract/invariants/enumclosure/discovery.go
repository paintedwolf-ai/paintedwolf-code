package enumclosure

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const providerProfileDir = "internal/llm/providerprofile"

var discoveryRule = invariants.Invariant{
	Name:    "provider-discovery-strategies-have-rationale",
	Claim:   "Provider discovery strategies have rationale.",
	Anchors: []invariants.Anchor{invariants.Decl(providerProfileDir, "DiscoveryStrategy")},
	Check: func(r *invariants.Run) {
		declaredItems := r.StringConstants(providerProfileDir, "DiscoveryStrategy", invariants.Value)
		var documentedItems []invariants.Item
		for strategy, rationale := range discoveryKeepSet {
			documentedItems = append(documentedItems, invariants.InputItem(invariants.InputSite{File: "lycaon/test/contract/invariants/enumclosure/discovery.go", Key: string(strategy)}))
			if strings.TrimSpace(rationale) == "" {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "discovery strategy %q has no rationale", strategy)
			}
		}
		r.ExactCoverage("discovery_strategies",
			invariants.Side{Name: "declared discovery strategies", Items: declaredItems},
			invariants.Side{Name: "documented strategies", Items: documentedItems},
		)
	},
}

var discoveryDispatchRule = invariants.Invariant{
	Name:  "provider-discovery-strategies-are-dispatched",
	Claim: "fetchDiscoveredModels handles every declared DiscoveryStrategy explicitly and never falls back to FromProfile in default.",
	Anchors: []invariants.Anchor{
		invariants.Decl(providerProfileDir, "DiscoveryStrategy"),
		invariants.Func("internal/llm", "fetchDiscoveredModels"),
	},
	Check: func(r *invariants.Run) {
		declaredItems := r.StringConstants(providerProfileDir, "DiscoveryStrategy", invariants.Value)
		strategyObj := r.TypedPackage(providerProfileDir).Types.Scope().Lookup("DiscoveryStrategy")
		if strategyObj == nil {
			r.Fatalf("%s.DiscoveryStrategy not found", providerProfileDir)
		}
		strategyType := strategyObj.Type()
		llmPkg := r.TypedPackage("internal/llm")
		fn := r.FuncDecl("internal/llm", "fetchDiscoveredModels")
		if fn == nil || fn.Body == nil {
			r.Fatalf("internal/llm.fetchDiscoveredModels has no body")
		}
		var handled []invariants.Item
		switches := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok || sw.Tag == nil {
				return true
			}
			if !types.Identical(types.Unalias(llmPkg.Info.TypeOf(sw.Tag)), types.Unalias(strategyType)) {
				return true
			}
			switches++
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				if len(cc.List) == 0 {
					ast.Inspect(cc, func(dn ast.Node) bool {
						call, ok := dn.(*ast.CallExpr)
						if !ok {
							return true
						}
						if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "FromProfile" {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "default arm in fetchDiscoveredModels must fail closed instead of falling back to FromProfile")
						}
						return true
					})
					continue
				}
				for _, expr := range cc.List {
					tv, ok := llmPkg.Info.Types[expr]
					if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
						r.ReportAt(expr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(expr.Pos())}, "fetchDiscoveredModels case must be a constant DiscoveryStrategy")
						continue
					}
					handled = append(handled, invariants.GoItem(constant.StringVal(tv.Value), expr.Pos()))
				}
			}
			return false
		})
		r.Expect(switches, "DiscoveryStrategy switches in fetchDiscoveredModels")
		r.ExactCoverage("discovery_dispatch",
			invariants.Side{Name: "declared discovery strategies", Items: declaredItems},
			invariants.Side{Name: "fetchDiscoveredModels switch arms", Items: handled},
		)
	},
}

// discoveryKeepSet records the listing capabilities each strategy needs.
var discoveryKeepSet = map[providerprofile.DiscoveryStrategy]string{
	providerprofile.DiscoveryConfigured: "Composable DiscoveryProfile over OpenAI-shaped /models " +
		"(Together type=chat + token pricing, OpenRouter output modalities, " +
		"OpenAI/generic id-only marked Untyped for fail-closed merge).",

	providerprofile.DiscoveryNone:             "Explicit opt-out — no live listing.",
	providerprofile.DiscoveryNativeGeneration: "Host-admitted artifact and device context capacity.",

	providerprofile.DiscoveryOllama: "Native GET /api/tags exposes feature flags (completion vs embedding); " +
		"OpenAI-compat /v1/models is id-only and mixes embed models.",

	providerprofile.DiscoveryLMStudio: "Native GET /api/v0/models exposes type∈{llm,vlm,embeddings}; " +
		"OpenAI-compat /v1/models omits type.",

	providerprofile.DiscoveryOMLX: "Native GET /v1/models/status exposes model_type∈{llm,vlm,embedding,…}; " +
		"OpenAI-compat /v1/models is id-only and mixes non-chat engines.",

	providerprofile.DiscoveryLiteLLM: "Native GET /model/info exposes model_info.mode (chat vs embedding/rerank); " +
		"OpenAI-compat /models is id-only (404 fallback marks Untyped).",

	providerprofile.DiscoveryGemini: "Native GET {v1beta}/models exposes supportedGenerationMethods " +
		"(generateContent + createCachedContent keep-set); OpenAI-compat /models is id-only.",

	providerprofile.DiscoveryVertexExpress: "Gemini native GET {v1beta}/models validates the express API key " +
		"and exposes supportedGenerationMethods; the Vertex express transport has no list method.",

	providerprofile.DiscoveryFireworks: "Serverless catalog control plane — not the OpenAI-compat /models shape.",

	providerprofile.DiscoveryCloudflareWorkersAI: "Workers AI account catalog + neuron usage analytics; " +
		"not a plain OpenAI-compat /models list.",

	providerprofile.DiscoveryAnthropic: "Anthropic GET /v1/models on the Messages API host — not OpenAI /models.",

	providerprofile.DiscoveryAzure: "Azure Resource Manager deployment list (AAD); data-plane /models " +
		"does not expose deployment control-plane rows.",

	providerprofile.DiscoveryBedrock: "Bedrock ListInferenceProfiles (Converse-usable ids); " +
		"ListFoundationModels / OpenAI-compat shapes are not reliable Converse keep-sets.",

	providerprofile.DiscoveryVertex: "Model Garden publishers/google/models with " +
		"supportedActions.openGenerationAiStudio; OpenAI-compat /models is not the Garden catalog.",
}
