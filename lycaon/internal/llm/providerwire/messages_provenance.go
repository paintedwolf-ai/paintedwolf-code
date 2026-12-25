package providerwire

import (
	"crypto/sha256"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

// SystemPreambleWithProvenance performs the exact same system-preamble merging
// and tool-system folding as SystemPreamble while returning, for each output
// message index, the original input message indices that contributed to it.
func SystemPreambleWithProvenance(messages []api.Message) ([]api.Message, [][]int) {
	out := make([]api.Message, 0, len(messages))
	origins := make([][]int, 0, len(messages))
	leading := SystemPreambleEnd(messages)
	if leading > 0 {
		parts := make([]string, 0, leading)
		mergedIdx := make([]int, 0, leading)
		preamble := messages[0]
		for i, message := range messages[:leading] {
			parts = append(parts, message.Content)
			mergedIdx = append(mergedIdx, i)
			if message.PromptCacheBreakpoint != api.PromptCacheTierNone {
				preamble.PromptCacheBreakpoint = message.PromptCacheBreakpoint
			}
		}
		preamble.Content = strings.Join(parts, "\n\n")
		out = append(out, preamble)
		origins = append(origins, mergedIdx)
	}
	for i := leading; i < len(messages); i++ {
		message := messages[i]
		if message.Role == api.MessageRoleSystem {
			if len(out) > 0 && out[len(out)-1].Role == api.MessageRoleTool {
				foldSystemIntoTool(&out[len(out)-1], message)
				origins[len(origins)-1] = append(origins[len(origins)-1], i)
				continue
			}
			message.Role = api.MessageRoleUser
		}
		out = append(out, message)
		origins = append(origins, []int{i})
	}
	return out, origins
}

// RecordHTTPAttempt executes send and counts one physical HTTP attempt on
// capture, if non-nil.
func RecordHTTPAttempt(
	capture *modelcall.RequestControlCapture,
	httpReq *http.Request,
	send func(*http.Request) (*http.Response, error),
) (*http.Response, error) {
	resp, err := send(httpReq)
	capture.RecordPhysicalAttempt()
	return resp, err
}

// SequentialWireMessage describes one emitted message in a sequential chat
// dialect (OpenAI-compatible or Ollama) for exact wire-block provenance.
type SequentialWireMessage struct {
	OriginIndices        []int
	PartCount            int
	ProviderInserted     bool
	ExpectedMergedDigest [sha256.Size]byte
}

// MergedMessageText reconstructs the exact merged text that
// SystemPreambleWithProvenance produces for origIndices from rawMsgs.
func MergedMessageText(rawMsgs []api.Message, origIndices []int) string {
	if len(origIndices) == 0 {
		return ""
	}
	firstIdx := origIndices[0]
	if firstIdx < 0 || firstIdx >= len(rawMsgs) {
		return ""
	}
	first := rawMsgs[firstIdx]
	if first.Role == api.MessageRoleSystem {
		parts := make([]string, 0, len(origIndices))
		for _, idx := range origIndices {
			if idx >= 0 && idx < len(rawMsgs) {
				parts = append(parts, rawMsgs[idx].Content)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	text := messageFragmentText(first)
	for _, idx := range origIndices[1:] {
		if idx >= 0 && idx < len(rawMsgs) {
			text = joinContent(text, rawMsgs[idx].Content)
		}
	}
	return text
}

func messageFragmentText(m api.Message) string {
	if m.Role == api.MessageRoleTool && m.Content == "" && m.ToolResult != nil {
		return m.ToolResult.Content
	}
	return m.Content
}

// BuildSequentialWireBlocks builds WireBlockProvenance entries for an adapter
// whose emitted wire messages map via entries[wireIdx], preserving N:1 merges
// (with per-source FragmentDigest and ExpectedMergedDigest), 1:N multi-part
// messages (BlockIndex 0..PartCount-1), and ProviderInserted messages.
func BuildSequentialWireBlocks(
	prov *modelcall.PromptProvenance,
	rawMsgs []api.Message,
	toolCount int,
	entries []SequentialWireMessage,
) []modelcall.WireBlockProvenance {
	if prov == nil {
		return nil
	}
	blocks := make([]modelcall.WireBlockProvenance, 0, toolCount+len(entries))
	toolSources := make([]modelcall.PromptSourceEntry, 0, toolCount)
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			toolSources = append(toolSources, src)
		}
	}
	for i := range toolCount {
		var spans []modelcall.PromptSourceSpan
		if i < len(toolSources) {
			spans = []modelcall.PromptSourceSpan{{
				SourceID:     toolSources[i].SourceID,
				Tier:         toolSources[i].Tier,
				MessageIndex: -1,
			}}
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputTools,
			MessageIndex: -1,
			BlockIndex:   i,
			Sources:      spans,
		})
	}
	for msgIdx, entry := range entries {
		partCount := entry.PartCount
		if partCount < 1 {
			partCount = 1
		}
		if entry.ProviderInserted || len(entry.OriginIndices) == 0 {
			for p := range partCount {
				blocks = append(blocks, modelcall.WireBlockProvenance{
					Section:          modelcall.ModelInputMessage,
					MessageIndex:     msgIdx,
					BlockIndex:       p,
					ProviderInserted: true,
				})
			}
			continue
		}
		for p := range partCount {
			origForPart := entry.OriginIndices
			// In a folded tool+system message with an inline image part,
			// only BlockIndex 0 carries the merged text; later parts belong
			// solely to the primary tool message.
			if p > 0 && len(origForPart) > 1 {
				origForPart = origForPart[:1]
			}
			spans := prov.SpansForMessageIndices(origForPart...)
			for i := range spans {
				spans[i].PartIndex = p
				spans[i].PartCount = partCount
				if len(spans) > 1 {
					if idx := spans[i].MessageIndex; idx >= 0 && idx < len(rawMsgs) {
						spans[i].FragmentDigest = sha256.Sum256([]byte(messageFragmentText(rawMsgs[idx])))
					}
				}
			}
			var expectedMerged [sha256.Size]byte
			if p == 0 && len(spans) > 1 {
				expectedMerged = entry.ExpectedMergedDigest
			}
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:              modelcall.ModelInputMessage,
				MessageIndex:         msgIdx,
				BlockIndex:           p,
				Sources:              spans,
				ExpectedMergedDigest: expectedMerged,
			})
		}
	}
	return blocks
}
