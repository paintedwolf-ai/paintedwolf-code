// Package oarcopy maps host occurrence keys onto declared copy-fact names.
package oarcopy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcore"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

const HostFactNamespace = "paintedwolf"

// CapabilitySnapshotKey carries typed host facts only during local formatting.
const CapabilitySnapshotKey = "_host_capability_snapshot"

// Standard profile names ([OAR-FACT-13]).
const (
	ProfileFilesystem    = "filesystem"
	ProfileContentSafety = "content-safety"
	ProfileMCP           = "mcp"
)

var (
	requiredCoreFacts     = sortedKeys(oarcore.CoreFacts())
	requiredCoreFunctions = sortedKeys(oarcore.CoreFunctions())
	standardProfileFacts  = buildStandardProfileFacts()
)

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// buildStandardProfileFacts lists each profile's facts and functions.
func buildStandardProfileFacts() map[string][]string {
	out := map[string][]string{}
	for name, def := range oarcore.StandardProfiles() {
		out[name] = append(sortedKeys(def.Facts), sortedKeys(def.Functions)...)
	}
	return out
}

// StandardProfileFacts returns each standard profile and its complete membership.
func StandardProfileFacts() map[string][]string {
	out := make(map[string][]string, len(standardProfileFacts))
	for k, v := range standardProfileFacts {
		out[k] = append([]string(nil), v...)
	}
	return out
}

var profileNames = buildPortableNames()

func buildPortableNames() map[string]bool {
	out := make(map[string]bool, len(requiredCoreFacts)+32)
	for _, name := range requiredCoreFacts {
		out[name] = true
	}
	for _, name := range requiredCoreFunctions {
		out[name] = true
	}
	for _, members := range standardProfileFacts {
		for _, name := range members {
			out[name] = true
		}
	}
	return out
}

// IsPortableFact reports whether name is a core or standard-profile identifier
// published without the host namespace prefix.
func IsPortableFact(name string) bool {
	return profileNames[strings.TrimSpace(name)]
}

var publishedFactNames = map[string]string{
	"reason":  "paintedwolf.rejection_reason",
	"field":   "paintedwolf.rejection_field",
	"profile": "paintedwolf.tool_profile",
}

var nextActionFlags = map[string]string{
	"list_delete_targets": "paintedwolf.purpose_list_delete_targets",
	"preview_stream":      "paintedwolf.purpose_preview_stream",
	"preview_query":       "paintedwolf.purpose_preview_query",
	"dry_run_preview":     "paintedwolf.purpose_dry_run_preview",
	"check_patch":         "paintedwolf.purpose_check_patch",
	"inspect_target":      "paintedwolf.purpose_inspect_target",
}

// deniedEffectFlags names each effect class a command was refused.
var deniedEffectFlags = map[string]string{
	string(toolcontract.CommandMutation):      "paintedwolf.denied_mutation",
	string(toolcontract.CommandExternalExec):  "paintedwolf.denied_external_exec",
	string(toolcontract.CommandNetworkEgress): "paintedwolf.denied_network_egress",
}

// FollowsOneValue reports whether a flag restates the one next_action or class
// of a refusal, so it never varies apart from that value.
func FollowsOneValue(fact string) bool {
	for _, flags := range []map[string]string{nextActionFlags, deniedEffectFlags} {
		for _, flag := range flags {
			if flag == fact {
				return true
			}
		}
	}
	return false
}

var toolPropertyFactNames = buildToolPropertyFactNames()

func buildToolPropertyFactNames() map[string]bool {
	bindings := toolcontract.ToolPropertyBindings()
	out := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		out[binding.FactName] = true
	}
	return out
}

// PublishToolProperties writes catalog-derived tool properties from a compiled
// invocation snapshot into out.
func PublishToolProperties(out map[string]any, classes toolcontract.InvocationClasses) {
	if out == nil {
		return
	}
	for _, binding := range toolcontract.ToolPropertyBindings() {
		out[binding.FactName] = binding.Read(classes)
	}
}

// DiagnosticFactsFromData rewrites occurrence keys onto declared fact names and
// derives diagnostic flags without classifying tool properties from metadata.
func DiagnosticFactsFromData(data map[string]any) map[string]any {
	out := map[string]any{}
	keys := sortedKeys(data)
	for _, key := range keys {
		if key == CapabilitySnapshotKey {
			continue
		}
		published := publishKey(key)
		if toolPropertyFactNames[published] {
			continue
		}
		if _, isAlias := publishedFactNames[strings.TrimSpace(key)]; isAlias {
			out[published] = data[key]
		}
	}
	for _, key := range keys {
		if key == CapabilitySnapshotKey {
			continue
		}
		published := publishKey(key)
		if toolPropertyFactNames[published] {
			continue
		}
		if _, isAlias := publishedFactNames[strings.TrimSpace(key)]; !isAlias {
			out[published] = data[key]
		}
	}
	publishParserFacts(out)
	tool, _ := data["tool"].(string)
	args, _ := data["tool_args"].(map[string]any)
	snapshot, observed := data[CapabilitySnapshotKey].(toolcontract.ToolCapabilitySnapshot)
	var contract *toolcontract.ToolCapabilitySnapshot
	if observed {
		contract = &snapshot
	}
	PublishInvocationRecovery(out, tool, args, contract)
	PublishDiagnosticKnowledge(out, data)
	publishSocketReferences(out, data)
	reason, _ := out["paintedwolf.rejection_reason"].(string)
	if reason == "" {
		if raw, ok := data["reason"]; ok {
			reason = fmt.Sprint(raw)
			if reason == "<nil>" {
				reason = ""
			}
		}
	}
	if reason != "" {
		out["paintedwolf.rejection_reason"] = reason
		switch reason {
		case "linked_storage_missing":
			out["paintedwolf.git_linked_storage_missing"] = true
		case "storage_link_not_followed":
			out["paintedwolf.git_storage_link_not_followed"] = true
		case "marks_of_another_bisect":
			out["paintedwolf.git_marks_of_another_bisect"] = true
		case "definition_changed":
			out["paintedwolf.mcp_definition_changed"] = true
		case "tool_removed":
			out["paintedwolf.mcp_tool_removed"] = true
		}
	}
	if classes, ok := data["class"].(string); ok {
		for _, class := range strings.Split(classes, ", ") {
			if flag, known := deniedEffectFlags[class]; known {
				out[flag] = true
			}
		}
	}
	if kind, ok := data["kind"].(string); ok && kind == "redirect" {
		out["paintedwolf.redirect"] = true
	}
	if position, ok := out["paintedwolf.secret_request_position"].(string); ok {
		switch position {
		case "url", "header_name", "header", "json_key", "form_name", "body":
			out["paintedwolf.secret_request_"+position] = true
		}
	}
	if place, ok := data["secret_place"].(string); ok && place != "" {
		switch place {
		case "builtin_argument":
			out["paintedwolf.secret_place_builtin_argument"] = true
		case "path":
			out["paintedwolf.secret_place_path"] = true
		case "here_document":
			out["paintedwolf.secret_place_here_document"] = true
		case "found_text":
			out["paintedwolf.secret_place_found_text"] = true
		case "redirect":
			out["paintedwolf.secret_place_redirect"] = true
		case "non_sink_option":
			out["paintedwolf.secret_place_non_sink_option"] = true
		}
	}
	if cmd, ok := data["native_command"].(string); ok && (cmd == "echo" || cmd == "printf") {
		out["paintedwolf.secret_place_text_command"] = true
	}
	if mode, ok := data["session_mode"].(string); ok && mode == "agent" {
		out["paintedwolf.mode_denied"] = true
	}
	if execOutcome, ok := data["command_execution"].(string); ok && execOutcome != "" {
		if _, exists := out["paintedwolf.execution_outcome"]; !exists {
			out["paintedwolf.execution_outcome"] = execOutcome
		}
	}
	if nextAction, _ := out["paintedwolf.next_action"].(string); nextAction != "" {
		if flag, ok := nextActionFlags[nextAction]; ok {
			out[flag] = true
		}
	}
	if operation, _ := out["paintedwolf.native_operation"].(string); operation != "" {
		if form := CommandFormOf(operation); form != "" {
			out["paintedwolf.command_form"] = form
		}
	}
	return out
}

// FactsFromData rewrites occurrence keys onto declared fact names and
// derives the boolean flags standalone copy rendering can test.
func FactsFromData(data map[string]any) map[string]any {
	out := DiagnosticFactsFromData(data)
	if tool, _ := data["tool"].(string); tool != "" {
		PublishToolProperties(out, toolcontract.InvocationClassesOf(tool))
	}
	return out
}

// CommandFormOf returns the single catalog command spelling for an operation
// or form-tool id. Operations with several command forms (or none) have no
// canonical spelling and map to "".
func CommandFormOf(operation string) string {
	operation = strings.TrimSpace(operation)
	if operation == "" {
		return ""
	}
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		return ""
	}
	for _, disposition := range catalog.Tools {
		if disposition.Tool == operation && len(disposition.CommandForms) == 1 {
			return disposition.CommandForms[0]
		}
	}
	return ""
}

func publishKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return key
	}
	if name, ok := publishedFactNames[key]; ok {
		return name
	}
	if profileNames[key] || strings.Contains(key, ".") {
		return key
	}
	return HostFactNamespace + "." + key
}
