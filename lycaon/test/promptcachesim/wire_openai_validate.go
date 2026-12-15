package promptcachesim

import (
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

func attachOpenAIPartMarkers(parsed *ParsedRequest, pos *WirePosition, part openaiWirePart, profile ResolvedProfile, idx int) {
	hasBP := part.PromptCacheBreakpoint != nil
	hasCC := part.CacheControl != nil
	if hasBP && hasCC {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "duplicate_marker", Message: "part carries both prompt_cache_breakpoint and cache_control", Position: idx, Blocking: true,
		})
		return
	}
	if hasBP {
		if part.PromptCacheBreakpoint.Mode != "explicit" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "invalid_marker_kind", Message: fmt.Sprintf("prompt_cache_breakpoint mode %q must be \"explicit\"", part.PromptCacheBreakpoint.Mode),
				Position: idx, Blocking: true,
			})
			return
		}
		if profile.Policy.Marker != providerprofile.PromptCacheMarkerBreakpoint {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "unexpected_marker_kind", Message: fmt.Sprintf("profile %q expects marker %q, got prompt_cache_breakpoint", profile.RouteProfile, profile.Policy.Marker),
				Position: idx, Blocking: true,
			})
			return
		}
		m := WireMarker{Kind: "prompt_cache_breakpoint", Location: pos.Section, PositionIndex: idx}
		pos.Marker = &m
		parsed.Markers = append(parsed.Markers, m)
	}
	if hasCC {
		if part.CacheControl.Type != "ephemeral" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "invalid_marker_kind", Message: fmt.Sprintf("cache_control type %q must be \"ephemeral\"", part.CacheControl.Type),
				Position: idx, Blocking: true,
			})
			return
		}
		if profile.Policy.Marker != providerprofile.PromptCacheMarkerCacheControl &&
			profile.Policy.Marker != providerprofile.PromptCacheMarkerCatalog {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "unexpected_marker_kind", Message: fmt.Sprintf("profile %q expects marker %q, got cache_control", profile.RouteProfile, profile.Policy.Marker),
				Position: idx, Blocking: true,
			})
			return
		}
		m := WireMarker{Kind: "cache_control", Location: pos.Section, PositionIndex: idx}
		pos.Marker = &m
		parsed.Markers = append(parsed.Markers, m)
	}
}

func validateOpenAIControls(parsed *ParsedRequest, wire openaiWireRequest, profile ResolvedProfile, opts ParseOptions) {
	if profile.MaxSlots > 0 && len(parsed.Markers) > profile.MaxSlots {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "slot_limit_exceeded", Message: fmt.Sprintf("request uses %d explicit markers, exceeding limit %d", len(parsed.Markers), profile.MaxSlots),
			Position: -1, Blocking: true,
		})
	}
	if wire.CacheControl != nil {
		if wire.CacheControl.Type != "ephemeral" {
			parsed.Violations = append(parsed.Violations, WireViolation{
				Code: "invalid_cache_control", Message: fmt.Sprintf("top-level cache_control type %q must be \"ephemeral\"", wire.CacheControl.Type),
				Position: -1, Blocking: true,
			})
		} else {
			m := WireMarker{Kind: "cache_control", Location: LocationTopLevel, PositionIndex: -1}
			parsed.TopLevelMarker = &m
			if !profile.AllowTopLevelVolatileTail && hasVolatileTail(parsed, opts) {
				parsed.Violations = append(parsed.Violations, WireViolation{
					Code: "top_level_marker_covers_volatile_tail", Message: "top-level cache_control covers volatile request tail on proxy route",
					Position: len(parsed.Positions) - 1, Blocking: true,
				})
			}
		}
	}
	if profile.Policy.Retention != "" && wire.PromptCacheRetention != "" && wire.PromptCacheRetention != profile.Policy.Retention {
		parsed.Violations = append(parsed.Violations, WireViolation{
			Code: "retention_mismatch", Message: fmt.Sprintf("prompt_cache_retention %q does not match policy %q", wire.PromptCacheRetention, profile.Policy.Retention),
			Position: -1, Blocking: false,
		})
	}
}

func openaiControlsDigest(wire openaiWireRequest) string {
	raw, _ := json.Marshal(struct {
		Model           string          `json:"model"`
		ToolChoice      json.RawMessage `json:"tool_choice,omitempty"`
		Temperature     *float64        `json:"temperature,omitempty"`
		ReasoningEffort string          `json:"reasoning_effort,omitempty"`
		Thinking        json.RawMessage `json:"thinking,omitempty"`
		Reasoning       json.RawMessage `json:"reasoning,omitempty"`
		ResponseFormat  json.RawMessage `json:"response_format,omitempty"`
	}{
		wire.Model, wire.ToolChoice, wire.Temperature, wire.ReasoningEffort,
		wire.Thinking, wire.Reasoning, wire.ResponseFormat,
	})
	return sha256Hex(raw)
}
