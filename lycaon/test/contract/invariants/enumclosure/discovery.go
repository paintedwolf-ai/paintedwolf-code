package enumclosure

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

const providerProfileDir = "internal/llm/providerprofile"

var discoveryRule = invariants.Invariant{
	Name:    "provider-discovery-strategies-have-rationale",
	Claim:   "Declared discovery strategies and documented nonempty rationales correspond one to one.",
	Anchors: []invariants.Anchor{invariants.Decl(providerProfileDir, "DiscoveryStrategy")},
	Check: func(r *invariants.Run) {
		declared := stringEnumValues(r, providerProfileDir, "DiscoveryStrategy")
		d := r.Declaration("test/contract/invariants/enumclosure", "discoveryKeepSet")
		spec, ok := d.Node.(*ast.ValueSpec)
		if !ok || len(spec.Values) != 1 {
			r.Fatalf("discoveryKeepSet needs a single initializer")
		}
		lit, ok := spec.Values[0].(*ast.CompositeLit)
		if !ok {
			r.Fatalf("discoveryKeepSet needs a literal")
		}
		var documented []snib.Item
		for _, elem := range lit.Elts {
			pair, ok := elem.(*ast.KeyValueExpr)
			if !ok {
				r.Fatalf("expected a discovery strategy and rationale")
			}
			strategy, keyStatus := r.StringValue(d.File, pair.Key, snib.ReportUse("strategy must be constant"))
			rationale, valueStatus := r.StringValue(d.File, pair.Value, snib.ReportUse("rationale must be constant"))
			if keyStatus != snib.StringConstant || valueStatus != snib.StringConstant {
				continue
			}
			documented = append(documented, snib.GoItem(strategy, pair.Key.Pos()))
			if strings.TrimSpace(rationale) == "" {
				r.ReportAt(pair.Value.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: strategy}, "discovery strategy %q has no rationale", strategy)
			}
		}
		r.ExactCoverage("agree_1", snib.Side{Name: "declared strategies", Items: enumItems(declared)}, snib.Side{Name: "documented strategies", Items: documented})
	},
}

var discoveryDispatchRule = invariants.Invariant{
	Name:    "provider-discovery-strategies-are-dispatched",
	Claim:   "fetchDiscoveredModels dispatches every declared DiscoveryStrategy in a single explicit switch.",
	Anchors: []invariants.Anchor{invariants.Decl(providerProfileDir, "DiscoveryStrategy"), invariants.Decl("internal/llm", "fetchDiscoveredModels")},
	Check: func(r *invariants.Run) {
		declared := stringEnumValues(r, providerProfileDir, "DiscoveryStrategy")
		profilePkg := r.TypedPackage(providerProfileDir)
		strategyObj, ok := profilePkg.Types.Scope().Lookup("DiscoveryStrategy").(*types.TypeName)
		if !ok {
			r.Fatalf("DiscoveryStrategy type not found in %s", providerProfileDir)
		}
		strategyType := strategyObj.Type()

		d := r.Declaration("internal/llm", "fetchDiscoveredModels")
		fn, ok := d.Node.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			r.Fatalf("fetchDiscoveredModels is not a function with a body")
		}
		info := r.TypedPackage("internal/llm").Info

		var (
			switches int
			handled  []snib.Item
		)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			sw, ok := n.(*ast.SwitchStmt)
			if !ok || sw.Tag == nil {
				return true
			}
			tagType := info.TypeOf(sw.Tag)
			if tagType == nil || !types.Identical(tagType, strategyType) {
				return true
			}
			switches++
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok || cc.List == nil {
					continue
				}
				for _, expr := range cc.List {
					if exprType := info.TypeOf(expr); exprType == nil || !types.Identical(exprType, strategyType) {
						r.ReportAt(expr.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "discovery-case-type:" + d.File.Site(expr.Pos())}, "fetchDiscoveredModels case must have type DiscoveryStrategy")
						continue
					}
					val, status := r.StringValue(d.File, expr, snib.ReportUse("fetchDiscoveredModels case must be a constant DiscoveryStrategy"))
					if status != snib.StringConstant {
						continue
					}
					handled = append(handled, snib.GoItem(val, expr.Pos()))
				}
			}
			return false
		})
		if switches != 1 {
			r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "fetchDiscoveredModels-switch-count"}, "fetchDiscoveredModels must have exactly one DiscoveryStrategy switch, found %d", switches)
			return
		}
		r.ExactCoverage(
			"agree_2",
			snib.Side{Name: "declared discovery strategies", Items: enumItems(declared)},
			snib.Side{Name: "fetchDiscoveredModels switch arms", Items: handled},
		)
	},
}

// discoveryKeepSet records the listing capabilities each strategy needs.
//
//nolint:unused // The rule reads the corpus for source positions and fixture overrides.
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
