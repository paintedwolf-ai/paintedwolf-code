package bedrock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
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
type bedrockHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type bedrockCaptureClient struct {
	base bedrockHTTPDoer
}

func newBedrockCaptureClient(base bedrockHTTPDoer) *bedrockCaptureClient {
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

// attachBedrockWireProvenanceFromOrigins builds WireBlocks directly from the
// exact system and message blocks emitted by projectMessagesWithOrigins.
func attachBedrockWireProvenanceFromOrigins(req *modelcall.CompletionRequest, sysOrigins []int, msgOrigins []bedrockBlockOrigin) {
	if req == nil || req.Provenance == nil {
		return
	}
	prov := req.Provenance.Clone()
	var blocks []modelcall.WireBlockProvenance

	if len(sysOrigins) > 0 {
		// Bedrock merges all leading system rows into a single system text block.
		// Stamp each span's FragmentDigest from its projected text so editing
		// one merged standing source never implicates an unchanged neighbor.
		spans := prov.SpansForMessageIndices(sysOrigins...)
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
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:              modelcall.ModelInputSystem,
			MessageIndex:         -1,
			BlockIndex:           0,
			Sources:              spans,
			ExpectedMergedDigest: expectedMerged,
		})
	}

	toolIdx := 0
	for _, src := range prov.Sources {
		if src.Tier == modelcall.PromptSourceTierTools {
			blocks = append(blocks, modelcall.WireBlockProvenance{
				Section:      modelcall.ModelInputTools,
				MessageIndex: -1,
				BlockIndex:   toolIdx,
				Sources:      []modelcall.PromptSourceSpan{{SourceID: src.SourceID, Tier: src.Tier, MessageIndex: -1, OrdFrom: src.OrdFrom, OrdThrough: src.OrdThrough}},
			})
			toolIdx++
		}
	}

	partCounts := make(map[int]int, len(msgOrigins))
	for _, o := range msgOrigins {
		partCounts[o.SourceIndex]++
	}
	partSeen := make(map[int]int, len(msgOrigins))
	for _, o := range msgOrigins {
		spans := prov.SpansForMessageIndices(o.SourceIndex)
		partIdx := partSeen[o.SourceIndex]
		partSeen[o.SourceIndex]++
		partCount := partCounts[o.SourceIndex]
		for i := range spans {
			spans[i].PartIndex = partIdx
			spans[i].PartCount = partCount
		}
		blocks = append(blocks, modelcall.WireBlockProvenance{
			Section:      modelcall.ModelInputMessage,
			Role:         o.Role,
			MessageIndex: o.MsgIndex,
			BlockIndex:   o.BlockIndex,
			Sources:      spans,
		})
	}

	prov.WireBlocks = blocks
	req.Provenance = prov
}

func nonsecretBedrockCredentialDigest(region, apiKey string) string {
	sum := sha256.Sum256([]byte(region + "\x00" + apiKey))
	return hex.EncodeToString(sum[:8])
}

func bedrockMsgEmittedOnWire(sourceIdx int, msgOrigins []bedrockBlockOrigin) bool {
	for _, o := range msgOrigins {
		if o.SourceIndex == sourceIdx {
			return true
		}
	}
	return false
}
