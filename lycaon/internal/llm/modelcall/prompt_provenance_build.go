package modelcall

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// BuildPromptProvenance builds the transient source-identity side-table for an
// assembled completion request. Only bounded digests, ranges, and typed facts
// are recorded—never raw prompt text.
func BuildPromptProvenance(
	messages []api.Message,
	toolMetas []tools.ToolMeta,
	sessionID, agentID, revision string,
) *PromptProvenance {
	prov := &PromptProvenance{
		AgentID: strings.TrimSpace(agentID),
	}
	prov.Sources = make([]PromptSourceEntry, 0, len(toolMetas)+len(messages))

	for _, meta := range toolMetas {
		digest, n := toolMetaDigest(meta)
		prov.Sources = append(prov.Sources, PromptSourceEntry{
			SourceID:      toolSourceID(meta.Name),
			Tier:          PromptSourceTierTools,
			RowKind:       "tool_schema",
			Revision:      revision,
			ContentDigest: digest,
			ByteLen:       n,
			MessageIndex:  -1,
		})
	}

	standingEnd, historyEnd := MessageTierBounds(messages)
	for i, msg := range messages {
		tier := MessageTier(i, standingEnd, historyEnd)
		digest, n := provenanceMessageDigest(msg)
		prov.Sources = append(prov.Sources, PromptSourceEntry{
			SourceID:        MessageSourceID(tier, i, msg),
			Tier:            tier,
			RowKind:         MessageRowKind(tier, msg),
			OrdFrom:         msg.Ord,
			OrdThrough:      msg.Ord,
			Lineage:         sessionID,
			Revision:        revision,
			ContentDigest:   digest,
			ByteLen:         n,
			MessageIndex:    i,
			CacheBreakpoint: msg.PromptCacheBreakpoint,
			Inputs:          msg.RequestAssembly.Inputs,
		})
	}
	return prov
}

// MessageTierBounds returns where the standing prefix and stable history end.
func MessageTierBounds(messages []api.Message) (standingEnd, historyEnd int) {
	standingEnd = len(messages)
	for i, m := range messages {
		if m.Role != api.MessageRoleSystem || isHostConversationEvent(m) {
			standingEnd = i
			break
		}
		if m.PromptCacheBreakpoint == api.PromptCacheTierStanding {
			standingEnd = i + 1
			break
		}
	}
	markedStanding := false
	for i, m := range messages {
		switch m.PromptCacheBreakpoint {
		case api.PromptCacheTierNone:
		case api.PromptCacheTierStanding:
			standingEnd = i + 1
			markedStanding = true
		case api.PromptCacheTierHistory:
			historyEnd = i + 1
		}
	}
	if !markedStanding && historyEnd == 0 {
		historyEnd = len(messages)
	}
	if historyEnd < standingEnd {
		historyEnd = standingEnd
	}
	return standingEnd, historyEnd
}

func isHostConversationEvent(m api.Message) bool {
	return m.Origin == api.MessageOriginHost && m.Visibility == api.MessageVisibilityInternal && m.Kind != ""
}

// MessageTier returns the tier of the row at idx.
func MessageTier(idx, standingEnd, historyEnd int) PromptSourceTier {
	switch {
	case idx < standingEnd:
		return PromptSourceTierStanding
	case idx < historyEnd:
		return PromptSourceTierHistory
	default:
		return PromptSourceTierTail
	}
}

// MessageSourceID names the logical source of a request row. The name stays the
// same for as long as the row stands for the same thing: project guidance is its
// file and an omission notice is its interval, whatever else the request holds.
func MessageSourceID(tier PromptSourceTier, idx int, msg api.Message) string {
	if rootID, path, ok := messageview.ProjectGuidanceFile(msg); ok {
		return fmt.Sprintf("%s:guidance:%s:%s", tier, rootID, path)
	}
	if signal := strings.TrimSpace(msg.HostSignalID); signal != "" && messageview.IsHistoryCoverageNotice(msg) {
		return fmt.Sprintf("%s:%s", tier, signal)
	}
	if id := strings.TrimSpace(msg.ID); id != "" {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			return "history:summary:" + id
		}
		return fmt.Sprintf("%s:%s", tier, id)
	}
	if kind := strings.TrimSpace(string(msg.Kind)); kind != "" {
		return fmt.Sprintf("%s:%s:%d", tier, kind, idx)
	}
	if tier == PromptSourceTierStanding && idx == 0 {
		return StandingSystemPromptSourceID
	}
	if msg.Ord > 0 {
		return fmt.Sprintf("%s:ord:%d", tier, msg.Ord)
	}
	return fmt.Sprintf("%s:%s:%d", tier, msg.Role, idx)
}

// MessageRowKind names what kind of row msg is in its tier.
func MessageRowKind(tier PromptSourceTier, msg api.Message) string {
	if messageview.IsCompactionSummary(msg.ContentParts) {
		return "compaction_summary"
	}
	if messageview.IsHistoryCoverageNotice(msg) {
		return "omission_notice"
	}
	if kind := strings.TrimSpace(string(msg.Kind)); kind != "" {
		return kind
	}
	if tier == PromptSourceTierStanding {
		return "standing_system"
	}
	if tier == PromptSourceTierTail {
		return "tail_inject"
	}
	return string(msg.Role)
}

func toolMetaDigest(meta tools.ToolMeta) ([sha256.Size]byte, int) {
	payload := struct {
		Name        string
		Description string
		Args        map[string]any
	}{meta.Name, meta.Description, meta.ArgsSchema}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, 0
	}
	return sha256.Sum256(raw), len(raw)
}

func provenanceMessageDigest(m api.Message) ([sha256.Size]byte, int) {
	payload := struct {
		Role      api.MessageRole
		Content   string
		Calls     []api.ToolCall `json:",omitempty"`
		Result    *api.ToolResult
		Artifacts []string `json:",omitempty"`
		Reasoning *api.ModelReasoning
	}{m.Role, m.Content, m.ToolCalls, m.ToolResult, m.ArtifactIDs, m.ModelReasoning}
	raw, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, 0
	}
	return sha256.Sum256(raw), len(raw)
}
