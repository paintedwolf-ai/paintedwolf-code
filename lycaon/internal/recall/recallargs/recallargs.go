// Package recallargs holds the recall tool's request arguments and builds the
// calls that submit them, for packages that teach recall without running it.
package recallargs

import "github.com/lycaon/lycaon/internal/hostsyntax"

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

// HandleCall is the recall call that returns what handle retains.
func HandleCall(handle string) hostsyntax.ToolCall {
	return QueryCall("handle:" + handle)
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
