package oarcopy

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestFactsFromDataPublishesReasonFieldAndPath(t *testing.T) {
	got := FactsFromData(map[string]any{
		"reason":     "unsupported field",
		"field":      "network",
		"path":       "src/main.go",
		"worker_leg": true,
	})
	if got["paintedwolf.rejection_reason"] != "unsupported field" {
		t.Fatalf("reason fact = %#v", got["paintedwolf.rejection_reason"])
	}
	if got["paintedwolf.rejection_field"] != "network" {
		t.Fatalf("field fact = %#v", got["paintedwolf.rejection_field"])
	}
	for _, key := range []string{"arg_validation_errors", "arg_validation_reason", "arg_validation_field"} {
		if _, present := got[key]; present {
			t.Fatalf("[OAR-FACT-10] diagnostic invented argument-check fact %s", key)
		}
	}
	if got["paintedwolf.path"] != "src/main.go" {
		t.Fatalf("path fact = %#v", got["paintedwolf.path"])
	}
	if _, ok := got["path"]; ok {
		t.Fatal("raw occurrence key leaked into published copy facts")
	}
	if got["paintedwolf.worker_leg"] != true {
		t.Fatalf("worker_leg = %#v", got["paintedwolf.worker_leg"])
	}
	if fields, _ := got["paintedwolf.capability_request_fields"].([]string); len(fields) != 0 || got["paintedwolf.capability_contract_known"] != false {
		t.Fatal("copy facts invented a capability contract for an unknown invocation")
	}
}

func TestFactsFromDataDoesNotSynthesizeBooleanFlagsFromFreeReason(t *testing.T) {
	for _, tc := range []struct {
		reason   string
		factName string
	}{
		{"bare_repo_scope", "paintedwolf.bare_repo_scope"},
		{"unpaginated_survey", "paintedwolf.unpaginated_survey"},
		{"opaque_overflow", "paintedwolf.opaque_overflow"},
		{"reference_required", "paintedwolf.reference_required"},
		{"grounding_escalated", "paintedwolf.grounding_escalated"},
		{"unescaped_newline", "paintedwolf.json_unescaped_newline"},
		{"unexpected_end", "paintedwolf.json_unexpected_end"},
		{"invalid_escape", "paintedwolf.json_invalid_escape"},
	} {
		got := FactsFromData(map[string]any{"reason": tc.reason})
		if got["paintedwolf.rejection_reason"] != tc.reason {
			t.Fatalf("reason %q not preserved as opaque rejection_reason: %#v", tc.reason, got)
		}
		if _, leaked := got[tc.factName]; leaked {
			t.Fatalf("free reason %q must not synthesize %s: %#v", tc.reason, tc.factName, got)
		}
	}
}

func TestCapabilityFactsRequireReceivingToolIdentity(t *testing.T) {
	for _, tool := range []string{"", "unknown_tool", "http_request", "command"} {
		got := FactsFromData(map[string]any{"tool": tool, "capability_request_fields": []string{"invented"}, "supports_host_execution": true})
		contract, known := toolcontract.Lookup(tool)
		fields, _ := got["paintedwolf.capability_request_fields"].([]string)
		if !slices.Equal(fields, contract.CapabilityRequestFields()) || got["paintedwolf.capability_contract_known"] != known {
			t.Fatalf("diagnostic metadata replaced the %q contract: %#v", tool, got)
		}
	}
}

func TestExplicitArgumentObservationsRemainSeparateFromDiagnostics(t *testing.T) {
	got := FactsFromData(map[string]any{"reason": "connection ended", "field": "response", "arg_validation_reason": "invalid count", "arg_validation_field": "count"})
	if got["paintedwolf.arg_validation_reason"] != "invalid count" || got["paintedwolf.arg_validation_field"] != "count" || got["paintedwolf.rejection_reason"] != "connection ended" || got["paintedwolf.rejection_field"] != "response" {
		t.Fatalf("[OAR-FACT-10] observations and diagnostics were conflated: %#v", got)
	}
}

func TestPortableVocabulary(t *testing.T) {
	if !IsPortableFact("breaker_count") || !IsPortableFact("fire_count_of") {
		t.Fatal("missing core facts or functions")
	}
	profiles := StandardProfileFacts()
	if !slices.Contains(profiles[ProfileMCP], "mcp_server_id") || !slices.Contains(profiles[ProfileFilesystem], "path_outside_scope") || !IsPortableFact("tool") || IsPortableFact("anchor") || IsPortableFact("paintedwolf.path") {
		t.Fatalf("unexpected portable vocabulary: %#v", profiles)
	}
}

func TestCommandFormOfFollowsCatalog(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		t.Fatalf("load command language catalog: %v", err)
	}
	var singleOps, multiOps int
	for _, disposition := range catalog.Tools {
		got := CommandFormOf(disposition.Tool)
		if len(disposition.CommandForms) == 1 {
			singleOps++
			if got != disposition.CommandForms[0] {
				t.Errorf("single-form CommandFormOf(%q) = %q, want %q", disposition.Tool, got, disposition.CommandForms[0])
			}
		} else {
			multiOps++
			if got != "" {
				t.Errorf("multi-form CommandFormOf(%q) = %q, want empty", disposition.Tool, got)
			}
		}
	}
	if singleOps == 0 || multiOps == 0 {
		t.Fatalf("catalog must exercise both single-form (%d) and multi-form (%d) operations", singleOps, multiOps)
	}
	for _, absent := range []string{"command", "absent_tool", ""} {
		if got := CommandFormOf(absent); got != "" {
			t.Errorf("CommandFormOf(%q) = %q, want empty", absent, got)
		}
	}
}

func TestDiagnosticFactsFromDataEnforcesExecutableGrammarBoundary(t *testing.T) {
	executable := ExecutableFacts()
	if len(executable) == 0 {
		t.Fatal("ExecutableFacts() returned empty")
	}
	encode := func(g hostsyntax.Grammar) any {
		switch g {
		case hostsyntax.GrammarShell:
			return hostsyntax.ShellCommand("ls")
		case hostsyntax.GrammarPython:
			return hostsyntax.PythonFolderPath("output", "body.txt")
		case hostsyntax.GrammarToolCall:
			return hostsyntax.NewToolCall("recall", nil, false)
		case hostsyntax.GrammarJSON:
			v, _ := hostsyntax.NewJSON("ok")
			return v
		default:
			t.Fatalf("unhandled grammar %v", g)
			return nil
		}
	}
	for bare, grammar := range executable {
		factName := HostFactNamespace + "." + bare
		// Plain string must never be promoted to a trusted executable fact.
		plain := DiagnosticFactsFromData(map[string]any{bare: "untrusted-plain-text"})
		if got, present := plain[factName]; present {
			t.Errorf("plain string promoted into executable fact %s: %#v", factName, got)
		}
		// Encoder-built value of the matching grammar must project cleanly.
		trusted := DiagnosticFactsFromData(map[string]any{bare: encode(grammar)})
		if got, ok := trusted[factName].(string); !ok || got == "" {
			t.Errorf("encoded %v value failed to project for %s: %#v", grammar, factName, trusted[factName])
		}
	}
	// Encoder-built syntax value must never project under a non-executable key.
	smuggled := DiagnosticFactsFromData(map[string]any{"path": hostsyntax.ShellCommand("rm -rf /")})
	if got, present := smuggled["paintedwolf.path"]; present {
		t.Errorf("encoded syntax smuggled into non-executable fact paintedwolf.path: %#v", got)
	}
}

func TestFactsFromDataDerivesCommandForm(t *testing.T) {
	got := FactsFromData(map[string]any{"native_operation": "find"})
	if got["paintedwolf.command_form"] != "find" {
		t.Fatalf("command leg lost its catalog spelling: %#v", got["paintedwolf.command_form"])
	}
	multi := FactsFromData(map[string]any{"native_operation": "write"})
	if _, present := multi["paintedwolf.command_form"]; present {
		t.Fatal("multi-form operation invented a canonical command spelling")
	}
	plain := FactsFromData(map[string]any{"path": "src"})
	if _, present := plain["paintedwolf.command_form"]; present {
		t.Fatal("tool leg invented a command form")
	}
}

func TestMissingCapabilityFactsCoverNewestCapabilityFields(t *testing.T) {
	// capability_request.host_resources and capability_request.direct_ip are
	// the newest catalog capability fields. Their missing_capability_* facts
	// must stay published and computed like the older fields; the closed
	// isolation outcome inventory has no TRY codes for them yet, so their
	// policy-copy consumers land with the capability copy workstream.
	facts := map[string]any{}
	PublishInvocationRecovery(facts, "command", map[string]any{"command": "fixture"}, nil)
	if facts["paintedwolf.missing_capability_host_resources"] != true || facts["paintedwolf.missing_capability_direct_ip"] != true {
		t.Fatalf("unrequested capability fields must read missing: host_resources=%v direct_ip=%v",
			facts["paintedwolf.missing_capability_host_resources"], facts["paintedwolf.missing_capability_direct_ip"])
	}
	requested := map[string]any{"command": "fixture", "capability_request": map[string]any{"host_resources": []string{"camera"}, "direct_ip": true}}
	granted := map[string]any{}
	PublishInvocationRecovery(granted, "command", requested, nil)
	if granted["paintedwolf.missing_capability_host_resources"] != false || granted["paintedwolf.missing_capability_direct_ip"] != false {
		t.Fatalf("requested capability fields must not read missing: host_resources=%v direct_ip=%v",
			granted["paintedwolf.missing_capability_host_resources"], granted["paintedwolf.missing_capability_direct_ip"])
	}
}

func TestCommandRecoveryUsesInvocationIdentity(t *testing.T) {
	for _, tool := range []string{"command", "write", "edit", ""} {
		facts := FactsFromData(map[string]any{"tool": tool, "command_surface": true})
		if facts["paintedwolf.command_surface"] != (tool == "command") {
			t.Fatalf("wrong recovery surface for %q: %v", tool, facts)
		}
	}
}

func TestFactsFromDataPublishesTheToolProfile(t *testing.T) {
	got := FactsFromData(map[string]any{"profile": "plan_write_only"})
	if got["paintedwolf.tool_profile"] != "plan_write_only" {
		t.Fatalf("tool profile fact = %#v", got["paintedwolf.tool_profile"])
	}
	if _, retired := got["paintedwolf.profile"]; retired {
		t.Fatal("published the retired paintedwolf.profile")
	}
}

func TestFactsFromDataPublishesSecretRequestPosition(t *testing.T) {
	positions := []string{"url", "header_name", "header", "json_key", "form_name", "body"}
	for _, position := range positions {
		t.Run(position, func(t *testing.T) {
			facts := FactsFromData(map[string]any{"secret_request_position": position})
			if facts["paintedwolf.secret_request_position"] != position {
				t.Fatalf("published position = %v, want %s", facts["paintedwolf.secret_request_position"], position)
			}
			for _, candidate := range positions {
				value, exists := facts["paintedwolf.secret_request_"+candidate]
				if exists != (candidate == position) || (exists && value != true) {
					t.Errorf("position %s flag = %v, present %t", candidate, value, exists)
				}
			}
		})
	}
}

func TestDiagnosticFactsFromDataNeverClassifiesOrForwardsToolProperties(t *testing.T) {
	diag := DiagnosticFactsFromData(map[string]any{
		"tool":                        "write",
		"tool_changes_files":          true,
		"paintedwolf.tool_is_task":    true,
		"tool_payload_chunkable":      true,
		"paintedwolf.tool_is_program": true,
		"reason":                      "bare_repo_scope",
	})
	if diag["paintedwolf.bare_repo_scope"] == true {
		t.Fatal("diagnostic text acquired the authority of a scope observation")
	}
	for _, fact := range []string{
		"paintedwolf.tool_changes_files",
		"paintedwolf.tool_is_task",
		"paintedwolf.tool_payload_chunkable",
		"paintedwolf.tool_is_program",
		"paintedwolf.tool_is_state",
		"paintedwolf.tool_is_delegation",
		"paintedwolf.tool_is_python",
		"paintedwolf.tool_is_handoff",
	} {
		if val, exists := diag[fact]; exists {
			t.Errorf("DiagnosticFactsFromData leaked tool property %s = %#v", fact, val)
		}
	}

	// Standalone copy projection resolves properties from tool and rejects conflicting raw metadata.
	standalone := FactsFromData(map[string]any{
		"tool":                     "read",
		"tool_changes_files":       true,
		"paintedwolf.tool_is_task": true,
	})
	if standalone["paintedwolf.tool_changes_files"] != false || standalone["paintedwolf.tool_is_task"] != false {
		t.Fatalf("standalone FactsFromData allowed conflicting raw metadata: %#v", standalone)
	}
	absent := FactsFromData(map[string]any{
		"tool_changes_files":       true,
		"paintedwolf.tool_is_task": true,
	})
	if _, leaked := absent["paintedwolf.tool_changes_files"]; leaked {
		t.Fatalf("absent tool leaked paintedwolf.tool_changes_files: %#v", absent)
	}
	if _, leaked := absent["paintedwolf.tool_is_task"]; leaked {
		t.Fatalf("absent tool leaked paintedwolf.tool_is_task: %#v", absent)
	}
}
