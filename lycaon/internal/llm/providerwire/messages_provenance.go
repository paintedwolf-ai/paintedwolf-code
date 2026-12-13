package providerwire

import (
	"context"
	"net/http"
	"strings"
	"time"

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

// RecordHTTPAttempt executes send and records one bounded physical HTTP attempt
// on capture (if non-nil), returning the attempt sequence ID for exact usage
// binding. Raw prompt text and sensitive headers are never retained on capture.
func RecordHTTPAttempt(
	ctx context.Context,
	capture *modelcall.RequestControlCapture,
	dialect modelcall.WireDialect,
	httpReq *http.Request,
	body []byte,
	send func(*http.Request) (*http.Response, error),
) (*http.Response, int, error) {
	started := time.Now().UTC()
	resp, err := send(httpReq)
	finished := time.Now().UTC()
	if capture == nil {
		return resp, 0, err
	}
	obs := modelcall.PhysicalAttemptObservation{
		Dialect:    dialect,
		Endpoint:   httpReq.URL.String(),
		Headers:    modelcall.SanitizeHeaders(httpReq.Header),
		StartedAt:  started,
		FinishedAt: finished,
	}
	switch {
	case err != nil && ctx.Err() != nil:
		obs.Outcome = modelcall.AttemptOutcomeCanceled
	case err != nil:
		obs.Outcome = modelcall.AttemptOutcomeFailed
	case resp != nil:
		obs.StatusCode = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			obs.Outcome = modelcall.AttemptOutcomeSucceeded
		} else {
			obs.Outcome = modelcall.AttemptOutcomeFailed
		}
	default:
		obs.Outcome = modelcall.AttemptOutcomeUnknown
	}
	seq := capture.RecordPhysicalAttempt(obs, body)
	modelcall.RecordAttemptSeqInContext(ctx, seq)
	return resp, seq, err
}

// BuildSequentialWireBlocks builds WireBlockProvenance entries for an adapter
// whose wire messages map via origins[wireIdx] -> original message indices,
// plus optional tool entries.
func BuildSequentialWireBlocks(
	prov *modelcall.PromptProvenance,
	toolCount int,
	origins [][]int,
	providerInserted map[int]bool,
) []modelcall.WireBlockProvenance {
	if prov == nil {
		return nil
	}
	blocks := make([]modelcall.WireBlockProvenance, 0, toolCount+len(origins))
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
	for msgIdx, origIndices := range origins {
		if providerInserted[msgIdx] || len(origIndices) == 0 {
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:          modelcall.ModelInputMessage,
				MessageIndex:     msgIdx,
				BlockIndex:       0,
				ProviderInserted: true,
			})
			continue
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			MessageIndex: msgIdx,
			BlockIndex:   0,
			Sources:      prov.SpansForMessageIndices(origIndices...),
		})
	}
	return blocks
}
