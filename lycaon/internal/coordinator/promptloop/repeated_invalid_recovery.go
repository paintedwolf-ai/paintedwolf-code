package promptloop

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// RepeatedInvalidRecoveryThreshold matches loopguard.DoomLoopMaxSameCodeRejects:
// one actionable correction after the first invalid call, then a terminal failure
// if the identical invalid call repeats with no relevant progress.
const RepeatedInvalidRecoveryThreshold = 2

// RepeatedInvalidToolCallError is a typed recoverable failure raised when the
// coordinator bounds repeated identical invalid tool-call recovery.
type RepeatedInvalidToolCallError struct {
	Tool            string
	Code            string
	ArgsFingerprint string
	ResponseCount   int
	TurnID          string
	MissingFields   []string
}

func (e *RepeatedInvalidToolCallError) Error() string {
	if e == nil {
		return "repeated invalid tool call"
	}
	base := fmt.Sprintf("repeated invalid tool call %q (%s) across %d responses without progress", e.Tool, e.Code, e.ResponseCount)
	if len(e.MissingFields) > 0 {
		base += fmt.Sprintf(" (missing required fields: %s)", strings.Join(e.MissingFields, ", "))
	}
	return base
}

// Recoverable reports that the episode failed cleanly and the session remains resumable.
func (e *RepeatedInvalidToolCallError) Recoverable() bool {
	return true
}

// AsRepeatedInvalidToolCallError extracts a RepeatedInvalidToolCallError from err.
func AsRepeatedInvalidToolCallError(err error) (*RepeatedInvalidToolCallError, bool) {
	var target *RepeatedInvalidToolCallError
	if errors.As(err, &target) && target != nil {
		return target, true
	}
	return nil, false
}

type repeatedInvalidEntry struct {
	tool          string
	lastCode      string
	responses     map[string]struct{}
	missingFields []string
}

type repeatedInvalidRecoveryTracker struct {
	entries map[string]*repeatedInvalidEntry
}

func (t *repeatedInvalidRecoveryTracker) reset() {
	if t == nil {
		return
	}
	t.entries = nil
}

func (t *repeatedInvalidRecoveryTracker) observeBatch(history []api.Message, assistantMessageID, turnID string, toolArgsDiags map[string]toolcontract.ToolCallArgsDiagnostic) *RepeatedInvalidToolCallError {
	if t == nil {
		return nil
	}
	assistantMessageID = strings.TrimSpace(assistantMessageID)
	if assistantMessageID == "" {
		return nil
	}
	for _, msg := range history {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		res := msg.ToolResult
		if strings.TrimSpace(res.AssistantMessageID) != assistantMessageID {
			continue
		}
		if res.Outcome != api.ToolResultOutcomeRejected {
			continue
		}
		code, isInvalidCode := invalidRecoveryRejectionCode(res)
		if code == "" {
			continue
		}
		toolName := strings.TrimSpace(res.Tool)
		fp, attributable := boundedInvalidArgsFingerprint(toolName, code, res.ToolCallID, res.ToolArgs, toolArgsDiags)
		if !attributable {
			continue
		}
		if t.entries == nil {
			t.entries = make(map[string]*repeatedInvalidEntry)
		}
		entry := t.entries[fp]
		if entry == nil {
			if !isInvalidCode {
				continue
			}
			entry = &repeatedInvalidEntry{
				tool:      toolName,
				responses: make(map[string]struct{}),
			}
			t.entries[fp] = entry
		}
		entry.lastCode = code
		entry.responses[assistantMessageID] = struct{}{}
		if missing := extractMissingFields(res); len(missing) > 0 {
			entry.missingFields = missing
		}
		if len(entry.responses) >= RepeatedInvalidRecoveryThreshold {
			resolvedTurnID := strings.TrimSpace(turnID)
			if resolvedTurnID == "" {
				resolvedTurnID = assistantMessageID
			}
			return &RepeatedInvalidToolCallError{
				Tool:            entry.tool,
				Code:            entry.lastCode,
				ArgsFingerprint: fp,
				ResponseCount:   len(entry.responses),
				TurnID:          resolvedTurnID,
				MissingFields:   slices.Clone(entry.missingFields),
			}
		}
	}
	return nil
}

// boundedInvalidArgsFingerprint returns a bounded SHA-256 hex digest for an
// attributable invalid tool call. Malformed or truncated calls with nil decoded
// args require pre-normalization raw-argument evidence so distinct attempts to
// shorten or repair a broken payload do not collide.
func boundedInvalidArgsFingerprint(toolName, code, toolCallID string, args map[string]any, toolArgsDiags map[string]toolcontract.ToolCallArgsDiagnostic) (string, bool) {
	normTool := normalizeToolName(toolName)
	var basis string
	switch code {
	case "TOOL_ARGS_MALFORMED", "TOOL_ARGS_TRUNCATED":
		diag, ok := toolArgsDiags[strings.TrimSpace(toolCallID)]
		if !ok || diag.RawDigest == "" {
			return "", false
		}
		basis = normTool + "\x00raw:" + diag.ParseOutcome + ":" + diag.RawDigest
	default:
		basis = normTool + "\x00" + canonicalArgsJSON(args)
	}
	sum := sha256.Sum256([]byte(basis))
	return fmt.Sprintf("%x", sum[:8]), true
}

func invalidRecoveryRejectionCode(res *api.ToolResult) (code string, isInvalidArgCode bool) {
	if res == nil {
		return "", false
	}
	var repeatCode string
	for _, raw := range res.Codes {
		c := strings.TrimSpace(raw)
		switch c {
		case "TOOL_ARGS_INVALID", "TOOL_ARGS_MALFORMED", "TOOL_ARGS_TRUNCATED":
			return c, true
		case "DOOM_LOOP_REPEAT", "DOOM_LOOP_CODE_REPEAT":
			if repeatCode == "" {
				repeatCode = c
			}
		}
	}
	for _, fb := range res.Feedback {
		c := strings.TrimSpace(fb.Code)
		switch c {
		case "TOOL_ARGS_INVALID", "TOOL_ARGS_MALFORMED", "TOOL_ARGS_TRUNCATED":
			return c, true
		case "DOOM_LOOP_REPEAT", "DOOM_LOOP_CODE_REPEAT":
			if repeatCode == "" {
				repeatCode = c
			}
		}
	}
	return repeatCode, false
}

func extractMissingFields(res *api.ToolResult) []string {
	if res == nil {
		return nil
	}
	for _, fb := range res.Feedback {
		if len(fb.Details) == 0 {
			continue
		}
		if paths, ok := fb.Details["missing_required_paths"]; ok {
			switch p := paths.(type) {
			case []string:
				if len(p) > 0 {
					return slices.Clone(p)
				}
			case []any:
				var out []string
				for _, item := range p {
					if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
						out = append(out, strings.TrimSpace(s))
					}
				}
				if len(out) > 0 {
					return out
				}
			}
		}
		if summary, ok := fb.Details["missing_required_arguments"].(string); ok && strings.TrimSpace(summary) != "" {
			return []string{strings.TrimSpace(summary)}
		}
	}
	return nil
}
