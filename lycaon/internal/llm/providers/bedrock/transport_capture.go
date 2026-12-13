package bedrock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
)

type bedrockSourceReqKey struct{}

type bedrockCaptureBinding struct {
	mu             sync.Mutex
	req            modelcall.CompletionRequest
	recordedOnce   bool
	lastAttemptSeq int
}

func withBedrockCaptureBinding(ctx context.Context, req modelcall.CompletionRequest) (context.Context, *bedrockCaptureBinding) {
	if req.ControlCapture == nil {
		return ctx, nil
	}
	attachBedrockWireProvenance(&req)
	binding := &bedrockCaptureBinding{req: req}
	ctx = modelcall.WithAttemptCapture(ctx, req.ControlCapture)
	ctx = context.WithValue(ctx, bedrockSourceReqKey{}, binding)
	return ctx, binding
}

func bedrockBindingFromContext(ctx context.Context) *bedrockCaptureBinding {
	if ctx == nil {
		return nil
	}
	binding, _ := ctx.Value(bedrockSourceReqKey{}).(*bedrockCaptureBinding)
	return binding
}

// bedrockCaptureClient wraps the AWS SDK HTTP client so every physical Bedrock
// Converse HTTP request captures the actual SDK-serialized wire JSON (including
// real cachePoint blocks and toolConfig) and sanitized headers, excluding AWS
// SigV4 and credential headers.
type bedrockCaptureClient struct {
	base *http.Client
}

func newBedrockCaptureClient(base *http.Client) *bedrockCaptureClient {
	return &bedrockCaptureClient{base: base}
}

func (c *bedrockCaptureClient) Do(httpReq *http.Request) (*http.Response, error) {
	capture := modelcall.AttemptCaptureFromContext(httpReq.Context())
	if capture == nil {
		return c.base.Do(httpReq)
	}
	var body []byte
	if httpReq.Body != nil {
		var err error
		body, err = io.ReadAll(httpReq.Body)
		_ = httpReq.Body.Close()
		if err != nil {
			return nil, err
		}
		httpReq.Body = io.NopCloser(bytes.NewReader(body))
		httpReq.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
	}
	binding := bedrockBindingFromContext(httpReq.Context())
	if binding != nil {
		binding.mu.Lock()
		if !binding.recordedOnce {
			binding.recordedOnce = true
			reqCopy := binding.req
			binding.mu.Unlock()
			capture.RecordDispatchWithDialect(reqCopy, modelcall.WireDialectBedrock, body)
		} else {
			binding.mu.Unlock()
		}
	} else {
		capture.RecordWithDialect(modelcall.WireDialectBedrock, body)
	}
	resp, seq, err := providerwire.RecordHTTPAttempt(
		httpReq.Context(),
		capture,
		modelcall.WireDialectBedrock,
		httpReq,
		body,
		c.base.Do,
	)
	if binding != nil && seq > 0 {
		binding.mu.Lock()
		binding.lastAttemptSeq = seq
		binding.mu.Unlock()
	}
	return resp, err
}

func attachBedrockWireProvenance(req *modelcall.CompletionRequest) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	var blocks []modelcall.WireBlockProvenance

	toolIdx := 0
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:      modelcall.ModelInputTools,
				MessageIndex: -1,
				BlockIndex:   toolIdx,
				Sources:      []modelcall.PromptSourceSpan{{SourceID: src.SourceID, Tier: src.Tier, MessageIndex: -1}},
			})
			toolIdx++
		}
	}

	preambleEnd := providerwire.SystemPreambleEnd(req.Messages)
	var sysIndices []int
	msgIdx := -1
	blockIdx := 0
	lastRole := ""

	addMsgBlock := func(role string, origIdx int, partIdx, partCount int) {
		if msgIdx < 0 || lastRole != role {
			msgIdx++
			blockIdx = 0
			lastRole = role
		}
		spans := prov.SpansForMessageIndices(origIdx)
		for i := range spans {
			spans[i].PartIndex = partIdx
			spans[i].PartCount = partCount
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			MessageIndex: msgIdx,
			BlockIndex:   blockIdx,
			Sources:      spans,
		})
		blockIdx++
	}

	for i, m := range req.Messages {
		switch m.Role {
		case api.MessageRoleSystem:
			if strings.TrimSpace(m.Content) == "" {
				continue
			}
			if i < preambleEnd {
				sysIndices = append(sysIndices, i)
			} else {
				addMsgBlock("user", i, 0, 1)
			}
		case api.MessageRoleAssistant:
			parts := 0
			if m.Content != "" {
				parts++
			}
			parts += len(m.ToolCalls)
			p := 0
			if m.Content != "" {
				addMsgBlock("assistant", i, p, parts)
				p++
			}
			for range m.ToolCalls {
				addMsgBlock("assistant", i, p, parts)
				p++
			}
		case api.MessageRoleTool:
			addMsgBlock("user", i, 0, 1)
		default:
			parts := 0
			if m.Content != "" {
				parts++
			}
			parts += len(m.ArtifactIDs)
			p := 0
			if m.Content != "" {
				addMsgBlock("user", i, p, parts)
				p++
			}
			for range m.ArtifactIDs {
				addMsgBlock("user", i, p, parts)
				p++
			}
		}
	}

	if len(sysIndices) > 0 {
		// Bedrock merges all leading system rows into a single system text block.
		// Stamp each span's FragmentDigest from its projected text so editing
		// one merged standing source never implicates an unchanged neighbor.
		spans := prov.SpansForMessageIndices(sysIndices...)
		parts := make([]string, 0, len(spans))
		for i := range spans {
			if idx := spans[i].MessageIndex; idx >= 0 && idx < len(req.Messages) {
				// bedrock_wire.go skips blank-only messages and joins original m.Content
				// with "\n\n", preserving significant whitespace such as trailing newlines.
				rawContent := req.Messages[idx].Content
				spans[i].FragmentDigest = sha256.Sum256([]byte(rawContent))
				parts = append(parts, rawContent)
			}
		}
		var expectedMerged [sha256.Size]byte
		if len(spans) > 1 {
			if raw, err := json.Marshal(struct {
				Text string `json:"text"`
			}{Text: strings.Join(parts, "\n\n")}); err == nil {
				expectedMerged = sha256.Sum256(raw)
			}
		}
		sysBlock := modelcall.WireBlockProvenance{
			Section:              modelcall.ModelInputSystem,
			MessageIndex:         -1,
			BlockIndex:           0,
			Sources:              spans,
			ExpectedMergedDigest: expectedMerged,
		}
		blocks = append([]modelcall.WireBlockProvenance{sysBlock}, blocks...)
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}
