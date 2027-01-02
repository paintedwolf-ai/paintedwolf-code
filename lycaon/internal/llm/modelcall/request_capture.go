package modelcall

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

// DispatchAttempt retains per-attempt normalized metadata without retaining
// prompt text beyond the request lifetime.
type DispatchAttempt struct {
	Dialect    WireDialect
	Controls   map[string]json.RawMessage
	Input      []ModelInputSegment
	Provenance *PromptProvenance
}

type RequestControlCapture struct {
	mu               sync.Mutex
	requests         []map[string]json.RawMessage
	attempts         []DispatchAttempt
	physicalCount    int
	input            []ModelInputSegment
	dialect          WireDialect
	provenance       *PromptProvenance
	emittedHistIdx   int
	emittedHistID    string
	emittedHistCount int
	hasEmittedHist   bool
	credentialGen    string
	// Wire receives serialized adapter requests only for an opted-in collection.
	Wire *WireCapture
}

// RecordDispatch records an adapter dispatch together with the request the
// adapter serialized, so an opted-in collection can render that request again.
func (c *RequestControlCapture) RecordDispatch(req CompletionRequest, body []byte) {
	c.RecordDispatchWithDialect(req, WireDialectUnknown, body)
}

// RecordDispatchWithDialect records an adapter dispatch with its exact wire
// dialect so marker stripping only touches grammar-defined paths.
func (c *RequestControlCapture) RecordDispatchWithDialect(req CompletionRequest, dialect WireDialect, body []byte) {
	if c == nil {
		return
	}
	c.Wire.record(&req, body)
	c.recordControls(dialect, req.Provenance, body)
}

// RecordEmittedHistoryBoundary records the actual history-tier cache checkpoint
// emitted by the provider adapter on the final wire payload, along with how
// many history-tier message checkpoints were emitted on that request.
func (c *RequestControlCapture) RecordEmittedHistoryBoundary(msgIdx int, msgID string, historyMarkerCount int) {
	if c == nil || msgIdx < 0 || strings.TrimSpace(msgID) == "" {
		return
	}
	if historyMarkerCount < 1 {
		historyMarkerCount = 1
	}
	c.mu.Lock()
	c.emittedHistIdx = msgIdx
	c.emittedHistID = strings.TrimSpace(msgID)
	c.emittedHistCount = historyMarkerCount
	c.hasEmittedHist = true
	c.mu.Unlock()
}

// LastEmittedHistoryBoundary returns the adapter-confirmed history-tier cache
// checkpoint emitted on the wire and how many history-tier markers were emitted.
func (c *RequestControlCapture) LastEmittedHistoryBoundary() (int, string, int, bool) {
	if c == nil {
		return -1, "", 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasEmittedHist {
		return -1, "", 0, false
	}
	return c.emittedHistIdx, c.emittedHistID, c.emittedHistCount, true
}

// RecordCredentialGeneration stores a nonsecret credential/route generation
// digest so cache-boundary lookups isolate across credential rotations.
func (c *RequestControlCapture) RecordCredentialGeneration(gen string) {
	if c == nil || strings.TrimSpace(gen) == "" {
		return
	}
	c.mu.Lock()
	c.credentialGen = strings.TrimSpace(gen)
	c.mu.Unlock()
}

// CredentialGeneration returns the nonsecret credential/route generation digest.
func (c *RequestControlCapture) CredentialGeneration() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.credentialGen
}

func (c *RequestControlCapture) Record(body []byte) {
	c.RecordWithDialect(WireDialectUnknown, body)
}

// RecordWithDialect records a serialized wire body with an explicit dialect.
func (c *RequestControlCapture) RecordWithDialect(dialect WireDialect, body []byte) {
	if c == nil {
		return
	}
	c.Wire.Record(body)
	c.recordControls(dialect, nil, body)
}

func (c *RequestControlCapture) recordControls(dialect WireDialect, prov *PromptProvenance, body []byte) {
	var wire map[string]json.RawMessage
	if json.Unmarshal(body, &wire) != nil {
		return
	}
	input := modelInputSegments(wire, dialect)
	controls := map[string]json.RawMessage{}
	for _, key := range []string{"reasoning_effort", "thinking", "reasoning", "max_tokens", "max_completion_tokens", "temperature", "output_config", "think", "prompt_cache_key", "prompt_cache_retention"} {
		if value, ok := wire[key]; ok {
			controls[key] = value
		}
	}
	for key, names := range map[string][]string{
		"options":          {"num_ctx", "num_predict", "temperature"},
		"generationConfig": {"maxOutputTokens", "temperature", "thinkingConfig"},
		"inferenceConfig":  {"maxTokens", "temperature"},
	} {
		if raw, ok := wire[key]; ok {
			var nested map[string]json.RawMessage
			if json.Unmarshal(raw, &nested) != nil {
				continue
			}
			selected := map[string]json.RawMessage{}
			for _, name := range names {
				if value, ok := nested[name]; ok {
					selected[name] = value
				}
			}
			if encoded, err := json.Marshal(selected); err == nil {
				controls[key] = encoded
			}
		}
	}
	clonedProv := prov.Clone()
	if clonedProv != nil {
		populateWireBlockDigests(wire, dialect, clonedProv.WireBlocks)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, controls)
	c.attempts = append(c.attempts, DispatchAttempt{
		Dialect:    dialect,
		Controls:   controls,
		Input:      input,
		Provenance: clonedProv,
	})
	c.input = input
	c.dialect = dialect
	if clonedProv != nil {
		c.provenance = clonedProv
	}
}

// Provenance returns the latest dispatch's captured provenance side-table.
func (c *RequestControlCapture) Provenance() *PromptProvenance {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.provenance.Clone()
}

// Dialect returns the latest dispatch's recorded wire dialect.
func (c *RequestControlCapture) Dialect() WireDialect {
	if c == nil {
		return WireDialectUnknown
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dialect
}

// Attempts returns all recorded dispatch attempts in order.
func (c *RequestControlCapture) Attempts() []DispatchAttempt {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]DispatchAttempt, len(c.attempts))
	for i, a := range c.attempts {
		out[i] = DispatchAttempt{
			Dialect:    a.Dialect,
			Controls:   a.Controls,
			Input:      append([]ModelInputSegment(nil), a.Input...),
			Provenance: a.Provenance.Clone(),
		}
	}
	return out
}

// RequestRenderer serializes a request exactly as an adapter would dispatch it,
// without contacting the provider. Adapters that implement it can be the
// serving target of a training collection.
type RequestRenderer interface {
	RenderRequest(ctx context.Context, req CompletionRequest) ([]byte, error)
}

func (c *RequestControlCapture) Snapshot() []map[string]json.RawMessage {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]json.RawMessage(nil), c.requests...)
}

// SourceRequestCapture retains only the latest outbound provider request.
type SourceRequestCapture struct {
	mu              sync.Mutex
	messages        []api.Message
	held            []*api.SourceContext
	responseAreas   projectroot.SessionAreas
	areasForSession func(string) projectroot.SessionAreas
}

func CaptureSourceRequest(req CompletionRequest) (CompletionRequest, *SourceRequestCapture) {
	capture := &SourceRequestCapture{}
	req.sourceCapture = capture
	return req, capture
}

// WithSessionAreas configures session-area resolution for ForCompletion without
// performing filesystem work inside sourceref.
func (capture *SourceRequestCapture) WithSessionAreas(
	responseAreas projectroot.SessionAreas,
	areasForSession func(string) projectroot.SessionAreas,
) {
	if capture == nil {
		return
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.responseAreas = responseAreas
	capture.areasForSession = areasForSession
}

// HoldSources takes the source locations off every row, so that they are neither
// sent, logged nor screened, and keeps them with the capture for ForCompletion.
func (req CompletionRequest) HoldSources() CompletionRequest {
	messages := req.Messages
	cloned := false
	for i, row := range messages {
		workerSources := row.WorkerSummary != nil && row.WorkerSummary.SourceContext != nil
		if row.SourceContext == nil && !workerSources {
			continue
		}
		if !cloned {
			messages, cloned = slices.Clone(messages), true
		}
		if row.SourceContext != nil {
			row.RequestAssembly.HeldSource = req.sourceCapture.hold(row.SourceContext)
			row.SourceContext = nil
		}
		if workerSources {
			summary := *row.WorkerSummary
			summary.SourceContext = nil
			row.WorkerSummary = &summary
		}
		messages[i] = row
	}
	req.Messages = messages
	return req
}

func (capture *SourceRequestCapture) hold(source *api.SourceContext) int {
	if capture == nil {
		return 0
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	capture.held = append(capture.held, source)
	return len(capture.held)
}

func (req CompletionRequest) CaptureSources() {
	if req.sourceCapture == nil {
		return
	}
	req.sourceCapture.mu.Lock()
	defer req.sourceCapture.mu.Unlock()
	req.sourceCapture.messages = append([]api.Message(nil), req.Messages...)
}

func (capture *SourceRequestCapture) ForCompletion(completion *Completion) *api.SourceContext {
	capture.mu.Lock()
	messages := slices.Clone(capture.messages)
	for i, row := range messages {
		if held := row.RequestAssembly.HeldSource; held > 0 {
			messages[i].SourceContext = capture.held[held-1]
		}
	}
	responseAreas := capture.responseAreas
	areasForSession := capture.areasForSession
	capture.mu.Unlock()
	var represented strings.Builder
	represented.WriteString(completion.Content)
	for _, call := range completion.ToolCalls {
		args, err := json.Marshal(call.Args)
		if err != nil {
			continue
		}
		represented.WriteByte('\n')
		represented.Write(args)
	}
	return sourceref.ForResponseWithAreas(messages, represented.String(), responseAreas, areasForSession)
}
