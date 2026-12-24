// Package promptassembly filters, pins, seals, and fits prepared transcript history for a model request.
package promptassembly

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

var assemblyLog = observability.LazyComponent("prompt_assembly")

// Config supplies the resolved policy for the history assembly pipeline.
type Config struct {
	CompactionViewApplied bool
	CompactionConfig      compaction.CompactionConfig
	SurfaceID             string
}

// Report describes prompt-history assembly steps applied for operator debug.
type Report struct {
	TokensBefore int
	TokensAfter  int
	Strategies   []string
}

// CompactionReport maps assembly token deltas into the compaction report shape.
func (r Report) CompactionReport() compaction.CompactionReport {
	return compaction.CompactionReport{
		TokensBefore: r.TokensBefore,
		TokensAfter:  r.TokensAfter,
	}
}

// Assemble prepares transcript history for complete-request budgeting.
func Assemble(sess *api.Session, history []api.Message, deps Config) ([]api.Message, Report) {
	if len(history) == 0 && !deps.CompactionViewApplied {
		return history, Report{}
	}
	out := history
	var strategies []string
	if deps.CompactionViewApplied {
		strategies = append(strategies, "compaction_view")
	}
	// After the compaction view so its ordinal splice stays on canonical history.
	out = api.FilterPromptHistory(out)
	strategies = append(strategies, "filter:prompt_history")
	// Pin before any stage that can drop rows, so they all see one protected set.
	out = MarkContextPins(sess, out, min(8192, max(256, deps.CompactionConfig.HardCeilingTokens/5)))

	report := Report{
		TokensBefore: compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(out)),
		Strategies:   strategies,
	}
	if surface.IsOverlayAdjudication(deps.SurfaceID) {
		out = compaction.DietOverlayPromoteMessages(out)
		report.Strategies = append(report.Strategies, "surface:overlay_promote")
	}
	sealed := sealToolRoleBodies(out)
	report.Strategies = append(report.Strategies, "seal:tool_bodies")
	out = restoreSealedToolBodies(out, sealed)
	// Filter again: membership restore can reattach chrome Kind from a stale view.
	out = api.FilterPromptHistory(out)
	report.TokensAfter = compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(out))
	if len(report.Strategies) > 0 {
		assemblyLog.Debug("prompt history assembled",
			"session_id", sessionID(sess),
			"tokens_before", report.TokensBefore,
			"tokens_after", report.TokensAfter,
			"strategies", report.Strategies,
		)
	}
	return out, report
}

func sessionID(sess *api.Session) string {
	if sess == nil {
		return ""
	}
	return sess.ID
}

// MarkContextPins keeps current instructions and a bounded recent instruction window.
func MarkContextPins(sess *api.Session, messages []api.Message, instructionTokens int) []api.Message {
	if sess == nil || len(messages) == 0 {
		return messages
	}
	out := messages
	copied := false
	latestIntent := api.UserIntentBoundary(messages) - 1
	remaining := instructionTokens
	charterPinned := false
	instructions := PinnedInstructions(messages)
	for i := len(messages) - 1; i >= 0; i-- {
		if len(messages[i].ToolCalls) > 0 || messages[i].ToolResult != nil {
			continue
		}
		if messages[i].Kind == api.MessageKindWorkerInstruction {
			if !copied {
				out = append([]api.Message(nil), messages...)
				copied = true
			}
			out[i].ContextPinned = instructions[messages[i].ID]
			continue
		}
		if !api.IsUserInstructionMessage(api.NormalizeMessageProvenance(messages[i])) && !(sess.IsWorkerChild() && pinnableCharterRow(messages[i])) {
			continue
		}
		cost := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(messages[i : i+1]))
		charter := sess.IsWorkerChild() && pinnableCharterRow(messages[i])
		if !copied {
			out = append([]api.Message(nil), messages...)
			copied = true
		}
		out[i].ContextPinned = false
		if i != latestIntent && (!charter || charterPinned) && cost > remaining {
			continue
		}
		remaining -= cost
		charterPinned = charterPinned || charter
		if !copied {
			out = append([]api.Message(nil), messages...)
			copied = true
		}
		out[i].ContextPinned = true
	}
	return out
}

// PinnedInstructions are the coordinator instructions in messages that no
// compaction or request fitting removes: the newest ones within the bound of a
// round's opening set. Each stays at the position it was sent.
func PinnedInstructions(messages []api.Message) map[string]bool {
	var pinned map[string]bool
	left := workerrecords.MaxFrameInstructionBytes
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Kind != api.MessageKindWorkerInstruction {
			continue
		}
		if left -= len(messages[i].Content); left < 0 {
			break
		}
		if pinned == nil {
			pinned = map[string]bool{}
		}
		pinned[messages[i].ID] = true
	}
	return pinned
}

// pinnableCharterRow identifies standalone worker charter rows.
func pinnableCharterRow(msg api.Message) bool {
	if len(msg.ToolCalls) > 0 || msg.ToolResult != nil {
		return false
	}
	switch msg.Role {
	case api.MessageRoleUser, api.MessageRoleSystem:
	case api.MessageRoleAssistant, api.MessageRoleTool:
		return false
	default:
		return false
	}
	return guidance.CarriesWorkerCharter(msg.Content)
}

// sealToolRoleBodies snapshots tool-role Content after durable and surface projections.
func sealToolRoleBodies(msgs []api.Message) map[string]string {
	if len(msgs) == 0 {
		return nil
	}
	out := make(map[string]string, len(msgs))
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool {
			continue
		}
		id := strings.TrimSpace(msg.ID)
		if id == "" {
			continue
		}
		out[id] = msg.Content
	}
	return out
}

// restoreSealedToolBodies writes sealed Content back onto surviving tool rows.
func restoreSealedToolBodies(msgs []api.Message, sealed map[string]string) []api.Message {
	if len(msgs) == 0 || len(sealed) == 0 {
		return msgs
	}
	for i := range msgs {
		if msgs[i].Role != api.MessageRoleTool {
			continue
		}
		id := strings.TrimSpace(msgs[i].ID)
		if id == "" {
			continue
		}
		body, ok := sealed[id]
		if !ok {
			continue
		}
		msgs[i].Content = body
		if msgs[i].ToolResult != nil {
			tr := *msgs[i].ToolResult
			tr.Content = body
			msgs[i].ToolResult = &tr
		}
	}
	return msgs
}
