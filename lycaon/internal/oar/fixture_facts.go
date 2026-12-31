package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
)

// factsToContext places a fixture's facts on a guard context: field-backed
// observations get their fields, and every fact is published by name.
func factsToContext(facts map[string]any) (*GuardContext, error) {
	gc := NewGuardContext()
	gc.FromScenario = true
	if facts == nil {
		return gc, nil
	}
	facts = fixtureFactBindings(facts)
	if v, ok := facts["tool"].(string); ok {
		gc.Invocation.Tool = v
	}
	if v, ok := facts["native_operation"].(string); ok {
		gc.Invocation.NativeOperation = v
	} else if v, ok := facts["operation"].(string); ok && v != gc.Invocation.Tool {
		gc.Invocation.NativeOperation = v
	}
	if v, ok := facts["session_posture"].(string); ok {
		gc.Session.SessionPosture = v
	}
	if v, ok := facts["session_mode"].(string); ok {
		gc.Session.SessionMode = v
	}
	if v, ok := facts["ask_worker_writes"].(bool); ok {
		gc.Workers.AskWorkerWrites = v
	}
	if v, ok := facts["tool_profile"].(string); ok {
		gc.Session.PermissionProfile = v
	}
	if v, ok := facts["session_role"].(string); ok {
		gc.SessionRoleObservation = newFixtureSessionRoleObservation(v)
	}
	if v, ok := facts["surface"].(string); ok {
		gc.Session.Surface = v
	}
	if v, ok := facts["phase"].(string); ok {
		gc.Session.Phase = v
	}
	if v, ok := facts["batch_phase"].(string); ok {
		gc.Workflow.BatchPhase = v
	}
	if v, ok := facts["session_id"].(string); ok {
		gc.Session.SessionID = v
	}
	if v, ok := facts["rejection_code"].(string); ok {
		if code, resolved := policycode.Resolve(v); resolved {
			gc.ObservedRejectCode = code
		}
	}
	if v, ok := facts["principal"].(string); ok {
		gc.Session.Principal = v
	}
	setFixtureMCPFields(gc, facts)
	setStringList := func(key string, dst *[]string) {
		list, ok := facts[key].([]any)
		if !ok {
			return
		}
		*dst = (*dst)[:0]
		for _, value := range list {
			if text, ok := value.(string); ok {
				*dst = append(*dst, text)
			}
		}
	}
	setStringList("content_roles", &gc.Content.ContentRoles)
	setStringList("content_origins", &gc.Content.ContentOrigins)
	setStringList("content_authorities", &gc.Content.ContentAuthorities)
	setStringList("content_trust_tiers", &gc.Content.ContentTrustTiers)
	setStringList("content_sources", &gc.Content.ContentSources)
	setStringList("principal_roles", &gc.Session.PrincipalRoles)
	if raw, present := facts["content_segment_count"]; present {
		v, ok := asFixtureInt64(raw)
		if !ok {
			return nil, fmt.Errorf("fixture fact %q: expected int64, got %T (%v)", "content_segment_count", raw, raw)
		}
		gc.Content.ContentSegmentCount = v
	}
	setBool := func(key string, dst *bool) {
		if v, ok := facts[key].(bool); ok {
			*dst = v
		}
	}
	setBool("workers_idle", &gc.Workers.WorkersIdle)
	setBool("claims_completion", &gc.Grounding.ClaimsCompletion)
	setBool("has_matching_ledger_job", &gc.Grounding.HasMatchingLedgerJob)
	setBool("stub_valid", &gc.Session.StubValid)
	setBool("tool_is_state", &gc.Invocation.ToolIsState)
	setBool("tool_is_python", &gc.Invocation.ToolIsPython)
	setBool("tool_is_program", &gc.Invocation.ToolIsProgram)
	setBool("tool_is_task", &gc.Invocation.ToolIsTask)
	setBool("tool_payload_chunkable", &gc.Invocation.ToolPayloadChunkable)
	setBool("tool_changes_files", &gc.Invocation.ToolChangesFiles)
	setBool("tool_is_delegation", &gc.Invocation.ToolIsDelegation)
	setBool("tool_is_handoff", &gc.Invocation.ToolIsHandoff)
	setBool("path_outside_scope", &gc.Access.PathOutsideScope)
	// Filesystem profile and host observations a fixture may set directly.
	setBool("path_denied", &gc.Rejection.PathDenied)
	setBool("not_found", &gc.Rejection.NotFound)
	setBool("is_directory", &gc.Rejection.IsDirectory)
	setBool("policy_denied", &gc.Rejection.PolicyDenied)
	setBool("content_contains_untrusted", &gc.Content.ContentContainsUntrusted)
	setBool("mcp_server_configured", &gc.MCP.MCPServerConfigured)
	setBool("mcp_server_enabled", &gc.MCP.MCPServerEnabled)
	setBool("mcp_call_ok", &gc.MCP.MCPCallOK)
	setBool("mcp_schema_matched", &gc.MCP.MCPSchemaMatched)
	if m, ok := facts["tool_args"].(map[string]any); ok {
		gc.Invocation.ToolArgs = m
	}
	if list, ok := facts["arg_validation_errors"].([]any); ok {
		gc.Invocation.ArgValidationErrors = nil
		for _, v := range list {
			if s, ok := v.(string); ok {
				gc.Invocation.ArgValidationErrors = append(gc.Invocation.ArgValidationErrors, s)
			}
		}
	}
	if raw, present := facts["prompt_injection_score"]; present {
		v, ok := asFixtureFloat64(raw)
		if !ok {
			return nil, fmt.Errorf("fixture fact %q: expected float64, got %T (%v)", "prompt_injection_score", raw, raw)
		}
		gc.Content.PromptInjectionScore = v
	}
	if raw, present := facts["jailbreak_score"]; present {
		v, ok := asFixtureFloat64(raw)
		if !ok {
			return nil, fmt.Errorf("fixture fact %q: expected float64, got %T (%v)", "jailbreak_score", raw, raw)
		}
		gc.Content.JailbreakScore = v
	}
	if raw, present := facts["repeat_count"]; present {
		v, ok := asFixtureInt64(raw)
		if !ok {
			return nil, fmt.Errorf("fixture fact %q: expected int64, got %T (%v)", "repeat_count", raw, raw)
		}
		gc.Counters.RepeatCount = v
	}
	if raw, present := facts["deferred_unactivated"]; present {
		v, ok := asFixtureInt64(raw)
		if !ok {
			return nil, fmt.Errorf("fixture fact %q: expected int64, got %T (%v)", "deferred_unactivated", raw, raw)
		}
		gc.Counters.DeferredUnactivated = v
	}
	if m, ok := facts["path_outside_scope_by_tool"].(map[string]any); ok {
		gc.Access.PathOutsideScopeByTool = map[string]bool{}
		for k, v := range m {
			if b, ok := v.(bool); ok {
				gc.Access.PathOutsideScopeByTool[k] = b
			}
		}
	}
	if v, ok := facts["anchor"].(string); ok {
		gc.Anchor = v
	}
	gc.DeriveToolClassFacts()
	attachFixtureMCPCatalog(gc, facts)
	populateFixtureInputs(gc, facts)
	return gc, nil
}

// setFixtureMCPFields places the server, tool and answer of an MCP call.
func setFixtureMCPFields(gc *GuardContext, facts map[string]any) {
	if v, ok := facts["mcp_server_id"].(string); ok {
		gc.MCP.MCPServerID = v
	}
	if v, ok := facts["mcp_tool_name"].(string); ok {
		gc.MCP.MCPToolName = v
	}
	if v, ok := facts["mcp_qualified_tool"].(string); ok {
		gc.MCP.MCPQualifiedTool = v
	}
	if v, ok := facts["mcp_error_code"].(string); ok {
		gc.MCP.MCPErrorCode = v
	}
	if m, ok := facts["mcp_result"].(map[string]any); ok {
		gc.MCP.MCPFields = m
	}
}

type fixtureMCPCatalog struct {
	configured []string
	enabled    []string
}

func (c fixtureMCPCatalog) ProviderConfigured(id string) bool {
	for _, s := range c.configured {
		if s == id {
			return true
		}
	}
	return false
}

func (c fixtureMCPCatalog) ProviderEnabled(id string) bool {
	for _, s := range c.enabled {
		if s == id {
			return true
		}
	}
	return false
}

func (c fixtureMCPCatalog) ConfiguredProviderIDs() []string { return c.configured }
func (c fixtureMCPCatalog) EnabledProviderIDs() []string    { return c.enabled }
func (c fixtureMCPCatalog) ResolveQualifiedTool(string) (string, string, bool) {
	return "", "", false
}

func attachFixtureMCPCatalog(gc *GuardContext, facts map[string]any) {
	var configured, enabled []string
	if list, ok := facts["mcp_configured_servers"].([]any); ok {
		for _, v := range list {
			if s, ok := v.(string); ok {
				configured = append(configured, s)
			}
		}
	}
	if list, ok := facts["mcp_enabled_servers"].([]any); ok {
		for _, v := range list {
			if s, ok := v.(string); ok {
				enabled = append(enabled, s)
			}
		}
	}
	if len(configured) > 0 || len(enabled) > 0 {
		gc.MCP.MCPCatalog = fixtureMCPCatalog{configured: configured, enabled: enabled}
	}
}

func populateFixtureInputs(gc *GuardContext, facts map[string]any) {
	decl := InstalledEngineDeclaration()
	reservedReview := reservedReviewFactNames(decl)
	attachFixtureReviewObservation(gc, decl, facts)
	gc.fixtureInputs = make(map[string]any, len(facts))
	gc.Published = make(map[string]any)
	for k, v := range facts {
		published := k
		if !strings.HasPrefix(k, oarcopy.HostFactNamespace+".") {
			if bareFactTiers[k] == FactTierHost {
				published = publishedName(k, FactTierHost)
			}
		}
		if reservedReview[k] || reservedReview[published] {
			continue
		}
		if isDeclaredObservationFunctionName(published) {
			gc.Published[published] = v
			continue
		}
		// Prefer explicit qualified key over bare alias if both were present.
		if _, already := gc.fixtureInputs[published]; !already || k == published {
			gc.fixtureInputs[published] = v
		}
	}
}

func isDeclaredObservationFunctionName(name string) bool {
	for _, fn := range observationFns {
		if publishedName(fn.name, fn.tier) == name {
			return true
		}
	}
	return false
}

// attachFixtureReviewObservation routes migrated review_detail fixture inputs through
// the typed ReviewObservation carrier so scenario/conformance fixtures undergo the
// same anchor-applicability and type validation as production occurrences.
func attachFixtureReviewObservation(gc *GuardContext, decl *EngineDeclaration, facts map[string]any) {
	if gc == nil || decl == nil || len(facts) == 0 {
		return
	}
	values := make(map[string]any)
	for _, f := range decl.HostFacts {
		if strings.TrimSpace(f.ReviewDetail) == "" {
			continue
		}
		raw, ok := facts[f.Name]
		if !ok {
			raw, ok = facts[BareFactName(f.Name)]
		}
		if !ok {
			continue
		}
		values[f.Name] = decodeFixtureFactValue(oarcore.FactType(f.Type), raw)
	}
	if len(values) > 0 {
		gc.fixtureReviewValues = values
	}
}

// fixtureFactBindings exposes published host facts to field-backed observations.
func fixtureFactBindings(facts map[string]any) map[string]any {
	out := make(map[string]any, len(facts))
	for name, value := range facts {
		out[name] = value
	}
	for name, value := range facts {
		bare := BareFactName(name)
		if bare == name {
			continue
		}
		if _, taken := out[bare]; !taken {
			out[bare] = value
		}
	}
	return out
}
