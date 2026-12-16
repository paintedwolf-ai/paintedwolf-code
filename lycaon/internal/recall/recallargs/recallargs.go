// Package recallargs holds the recall tool's request arguments and builds the
// calls that submit them, for packages that teach recall without running it.
package recallargs

import "github.com/lycaon/lycaon/internal/hostsyntax"

// Record views the host teaches by name.
const (
	RecordViewHeldCall       = "held.call"
	RecordViewSharedFindings = "shared.findings"
)

// HistoryRequest addresses recorded rows in the caller's own session.
type HistoryRequest struct {
	Format     string `json:"format,omitempty"`
	BodyRunes  int    `json:"body_runes,omitempty"`
	Search     string `json:"search,omitempty"`
	AfterOrd   int64  `json:"after_ord"`
	ThroughOrd int64  `json:"through_ord"`
	SourceSeq  int64  `json:"source_seq,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

// RecordRequest selects one typed record view and its parameters.
type RecordRequest struct {
	View   string         `json:"view"`
	Params map[string]any `json:"params,omitempty"`
}

// HandleCall is the recall call that returns what handle retains.
func HandleCall(handle string) hostsyntax.ToolCall {
	return QueryCall("handle:" + handle)
}

// HandleWindowCall is the recall call that pages what handle retains from
// line startLine.
func HandleWindowCall(handle string, startLine int) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:" + handle, "window": map[string]any{"start_line": startLine}}, false)
}

// QueryCall is the recall call that searches for query.
func QueryCall(query string) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("recall", map[string]any{"query": query}, false)
}

// LegTermCall is the recall call that searches what leg legID observed; its
// reader puts a search term in place of <term>.
func LegTermCall(legID string) hostsyntax.ToolCall {
	return QueryCall("leg:" + legID + " <term>")
}

// HistoryCall is the recall call that submits request.
func HistoryCall(request HistoryRequest) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("recall", map[string]any{"history": request}, false)
}

// HistoryIndexCall is the recall call that pages the recorded history index
// through throughOrd.
func HistoryIndexCall(throughOrd int64) hostsyntax.ToolCall {
	return HistoryCall(HistoryRequest{ThroughOrd: throughOrd})
}

// RecordCall is the recall call that reads one record view.
func RecordCall(request RecordRequest) hostsyntax.ToolCall {
	return hostsyntax.NewToolCall("recall", map[string]any{"record": request}, false)
}

// HeldCallCall is the recall call that reads a settled held call's result.
func HeldCallCall(handle string) hostsyntax.ToolCall {
	return RecordCall(RecordRequest{View: RecordViewHeldCall, Params: map[string]any{"handle": handle}})
}

// SharedFindingCall is the recall call that reads one shared finding's body.
func SharedFindingCall(id int64) hostsyntax.ToolCall {
	return RecordCall(RecordRequest{View: RecordViewSharedFindings, Params: map[string]any{"finding_id": id}})
}

// SharedFindingsAfterCall is the recall call that reads the shared findings
// page after id.
func SharedFindingsAfterCall(id int64) hostsyntax.ToolCall {
	return RecordCall(RecordRequest{View: RecordViewSharedFindings, Params: map[string]any{"findings_after": id}})
}
