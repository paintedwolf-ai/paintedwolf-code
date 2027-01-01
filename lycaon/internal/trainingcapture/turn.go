// Package trainingcapture writes opt-in collection evidence, never acceptance
// or quality labels. The collector joins these records to settled host receipts.
//
// A training row pairs the request a student will be served with the response a
// student should emit. The capture therefore records the exact teacher dispatch
// as provenance, and renders the same screened request through the student's
// configured serving provider, which is the training input.
package trainingcapture

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/pkg/api"
)

// Schema and FactSchema name the capture records this package writes.
const (
	Schema     = "pw-training-turn/1"
	FactSchema = "pw-training-fact/1"
)

type contextKey struct{}

// Policy is what the host supplies to a collection turn.
type Policy struct {
	// StorageChanges reports whether the durable transcript policy would change
	// a message; content it would not persist never enters a training artifact.
	StorageChanges func(api.Message) bool
	// Render serializes a request as the configured provider would dispatch it
	// to model, returning the provider's kind.
	Render func(ctx context.Context, provider, model string, req modelcall.CompletionRequest) (string, []byte, error)
	// Surface reports the host facts that shaped a request offering these tools.
	Surface func(ctx context.Context, offered []string) (PromptSurface, error)
}

// PromptSurface is what selected one request's surface, from host state alone:
// each offered tool and why it is offered, the procedure units those offers
// attached, the skill the turn was told about, and the turn-load decision in effect.
type PromptSurface struct {
	Tools []OfferedTool  `json:"tools"`
	Units []RenderedUnit `json:"units"`
	Skill *NamedSkill    `json:"skill,omitempty"`
	// TurnLoadReceiptID is the latest turn-load decision of the session; zero
	// when the session has made none.
	TurnLoadReceiptID int64 `json:"turn_load_receipt_id,omitempty"`
	// Engine labels the decision model and head that answered it.
	Engine string `json:"engine,omitempty"`
	// CatalogRevision identifies the unit descriptions the engine scored.
	CatalogRevision string `json:"catalog_revision,omitempty"`
}

// OfferedTool is one tool on the request. Source is standing for the floor,
// otherwise the turn-load source: predicted, requested, fallback or companion.
type OfferedTool struct {
	Tool   string `json:"tool"`
	Source string `json:"source"`
	// With names the family member a companion load came with.
	With string `json:"with,omitempty"`
}

// RenderedUnit is a procedure unit on the request. AttachedBy lists the offered
// tools that attached it; it is empty for a unit every request of its host renders.
type RenderedUnit struct {
	ID         string   `json:"id"`
	AttachedBy []string `json:"attached_by,omitempty"`
}

// NamedSkill is the skill the turn was told about. Tool names the loadable tool whose
// first call selected it; empty when the turn's opening decision did.
type NamedSkill struct {
	Name string `json:"name"`
	Tool string `json:"tool,omitempty"`
}

type Turn struct {
	root     string
	students []student
	record   Record
	records  []Record
	wire     *modelcall.WireCapture
	raw      *observedResponse
	policy   Policy
}

// student is the configured provider and model the student will be served through.
type student struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type Record struct {
	Schema     string `json:"schema"`
	Epoch      string `json:"epoch"`
	SessionID  string `json:"session_id"`
	MessageID  string `json:"message_id"`
	OutputID   string `json:"output_id"`
	CallID     string `json:"call_id"`
	Surface    string `json:"surface"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Dispatches int    `json:"dispatches"`
	Settled    bool   `json:"settled"`
	Reason     string `json:"exclusion_reason,omitempty"`
	// Normalized names host changes the target absorbs; ModifiedFields names the
	// emitted fields the host changed, which exclude the turn. Both are field
	// names only, kept on exclusions so a collection can see why rows were lost.
	Normalized     []string `json:"normalized,omitempty"`
	ModifiedFields []string `json:"modified_fields,omitempty"`
	// PolicyLocation is the request message the durable transcript policy would change.
	PolicyLocation  string          `json:"policy_location,omitempty"`
	PromptSurface   *PromptSurface  `json:"prompt_surface,omitempty"`
	StudentProvider string          `json:"student_provider"`
	StudentKind     string          `json:"student_kind,omitempty"`
	StudentModel    string          `json:"student_model"`
	Request         json.RawMessage `json:"request,omitempty"`
	StudentRequest  json.RawMessage `json:"student_request,omitempty"`
	Response        json.RawMessage `json:"response,omitempty"`
}

// response is what a student emits for one turn: text and tool calls.
type response struct {
	Content string         `json:"content"`
	Calls   []api.ToolCall `json:"tool_calls"`
}

// observedCall snapshots one raw tool call at Observe time so later in-place
// mutations to call.Args cannot hide host changes.
type observedCall struct {
	id      string
	key     string
	argless bool
}

type observedResponse struct {
	content string
	calls   []observedCall
}

// config is the opt-in collection: a private absolute directory, an epoch, and
// the configured provider and model the student will be served through.
func config() (root, epoch string, students []student, ok bool) {
	root, epoch = os.Getenv("PW_TRAINING_CAPTURE_DIR"), os.Getenv("PW_TRAINING_EPOCH")
	if json.Unmarshal([]byte(os.Getenv("PW_TRAINING_STUDENTS")), &students) != nil || len(students) == 0 {
		return root, epoch, nil, false
	}
	seen := map[student]bool{}
	for _, s := range students {
		if s.Provider == "" || s.Model == "" || seen[s] {
			return root, epoch, nil, false
		}
		seen[s] = true
	}
	return root, epoch, students, filepath.IsAbs(root) && epoch != ""
}

// Begin is disabled unless the collection is fully configured. It does not
// enable debug logs or provider credentials.
func Begin(ctx context.Context, session, message, output string) (context.Context, *Turn) {
	root, epoch, s, ok := config()
	if !ok {
		return ctx, nil
	}
	t := &Turn{root: root, students: s, wire: &modelcall.WireCapture{}, record: Record{
		Schema: Schema, Epoch: epoch, SessionID: session,
		MessageID: message, OutputID: output,
	}}
	return context.WithValue(ctx, contextKey{}, t), t
}

func Prepare(ctx context.Context, req modelcall.CompletionRequest, policy Policy) modelcall.CompletionRequest {
	t, _ := ctx.Value(contextKey{}).(*Turn)
	if t == nil {
		return req
	}
	t.record.CallID, t.record.Surface = req.Debug.CallID, req.Debug.Surface
	t.policy = policy
	if policy.Surface == nil {
		t.record.Reason = "collection_policy_unavailable"
	} else {
		offered := make([]string, 0, len(req.Tools))
		for _, meta := range req.Tools {
			offered = append(offered, meta.Name)
		}
		surface, err := policy.Surface(ctx, offered)
		if err != nil {
			t.record.Reason = "prompt_surface_unavailable"
		} else {
			t.record.PromptSurface = &surface
		}
	}
	req.ControlCapture = &modelcall.RequestControlCapture{Wire: t.wire}
	return req
}

// Observe captures visible output before host normalization. Reasoning remains
// outside the target; scripted or failed responses are excluded.
// The provider and model are the ones the call was dispatched to; a collected
// stream does not always carry them on the completion.
func Observe(ctx context.Context, completion *modelcall.Completion, failed bool, provider, model string) {
	t, _ := ctx.Value(contextKey{}).(*Turn)
	if t == nil {
		return
	}
	t.record.Provider, t.record.Model = provider, model
	if failed || completion == nil {
		t.record.Reason = "provider_failed"
		return
	}
	if completion.Scripted {
		t.record.Reason = "unsupported_response"
		return
	}
	calls := make([]observedCall, len(completion.ToolCalls))
	for i, call := range completion.ToolCalls {
		calls[i] = observedCall{
			id:      call.ID,
			key:     callKey(call),
			argless: len(call.Args) == 0 && !call.ArgsTruncated && !call.ArgsMalformed,
		}
	}
	t.raw = &observedResponse{content: completion.Content, calls: calls}
}

// Settled records the training input and target once the host settled the
// output. The target is the settled message when the host changed only what a
// student never emits (call identifiers, duplicate or argument-less sibling
// calls it removed): the receipts that admit the turn name the settled calls.
// The settled message is already storage-safe, so a durable-policy change to the
// response surfaces here as modified content.
func Settled(ctx context.Context, output string, message api.Message) {
	t, _ := ctx.Value(contextKey{}).(*Turn)
	if t == nil {
		return
	}
	t.record.OutputID, t.record.Settled = output, output != ""
	if t.record.Reason != "" {
		return
	}
	if t.raw == nil {
		t.record.Reason = "missing_response"
		return
	}
	settled := response{Content: message.Content, Calls: append([]api.ToolCall{}, message.ToolCalls...)}
	t.record.Normalized, t.record.ModifiedFields = compareResponses(*t.raw, settled)
	if len(t.record.ModifiedFields) > 0 {
		t.record.Reason = "host_modified_response"
		return
	}
	_, source, count := t.wire.Snapshot()
	if count != 1 || source == nil {
		return // Finish names the dispatch fault.
	}
	if t.policy.StorageChanges == nil || t.policy.Render == nil {
		t.record.Reason = "collection_policy_unavailable"
		return
	}
	for i, msg := range source.Messages {
		if t.policy.StorageChanges(msg) {
			t.record.Reason, t.record.PolicyLocation = "transcript_policy_changes_request", fmt.Sprintf("messages[%d]", i)
			return
		}
	}
	t.records = nil
	for _, student := range t.students {
		record := t.record
		record.StudentProvider, record.StudentModel = student.Provider, student.Model
		kind, rendered, err := t.policy.Render(ctx, student.Provider, student.Model, *source)
		if err != nil {
			record.Reason = "student_cannot_be_served"
		} else if response, err := json.Marshal(settled); err != nil {
			record.Reason = "unsupported_response"
		} else {
			record.StudentKind, record.StudentRequest, record.Response = kind, rendered, response
		}
		t.records = append(t.records, record)
	}
}

// compareResponses separates host normalizations from changes to emitted text,
// tool names, or arguments. Settled calls must appear, in order, among the raw
// calls, and any dropped raw call must be either a duplicate of a settled call
// or an argument-less call; presentation fields the host adds are not part of
// what a student emits.
func compareResponses(raw observedResponse, settled response) (normalized, modified []string) {
	if raw.content != settled.Content {
		modified = append(modified, "content")
	}
	settledKeys := make(map[string]bool, len(settled.Calls))
	for _, call := range settled.Calls {
		settledKeys[callKey(call)] = true
	}
	next, idsChanged := 0, false
	for _, call := range settled.Calls {
		key := callKey(call)
		for next < len(raw.calls) && raw.calls[next].key != key {
			skipped := raw.calls[next]
			if !skipped.argless && !settledKeys[skipped.key] {
				return normalized, append(modified, "tool_calls")
			}
			next++
		}
		if next == len(raw.calls) {
			return normalized, append(modified, "tool_calls")
		}
		idsChanged = idsChanged || raw.calls[next].id != call.ID
		next++
	}
	for ; next < len(raw.calls); next++ {
		skipped := raw.calls[next]
		if !skipped.argless && !settledKeys[skipped.key] {
			return normalized, append(modified, "tool_calls")
		}
	}
	if len(settled.Calls) < len(raw.calls) {
		normalized = append(normalized, "dropped_calls")
	}
	if idsChanged {
		normalized = append(normalized, "call_ids")
	}
	return normalized, modified
}

func callKey(call api.ToolCall) string {
	args, err := json.Marshal(call.Args)
	if err != nil {
		args = []byte(fmt.Sprintf("unencodable:%p", &call))
	}
	return fmt.Sprintf("%s\x00%s\x00%t\x00%t", call.Name, args, call.ArgsTruncated, call.ArgsMalformed)
}
