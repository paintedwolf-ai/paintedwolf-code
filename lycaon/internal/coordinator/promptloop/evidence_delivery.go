package promptloop

import (
	"errors"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/pkg/api"
)

var errDeliveryOverflow = errors.New("stamped evidence exceeds the tool result budget")

// The store knows the ordinal and stamped highlights only inside its transaction.
// Measure both projections there, before any row or artifact becomes searchable.
func (view toolPresentation) deliveryCheck(limit int, stored *api.Message, transient **api.Message, st *promptLoopTurnState) evidence.DeliveryCheck {
	if limit <= 0 {
		return nil
	}
	return func(handle, patched string) error {
		row := stampDeliveryRow(deliveryCopy(stored), view, handle, patched, st)
		if !fitsDelivery(row, view.note, limit) {
			return errDeliveryOverflow
		}
		if transient != nil && *transient != nil && (row.ToolResult == nil || row.ToolResult.Outcome != api.ToolResultOutcomeRejected) {
			raw := deliveryCopy(*transient)
			view.frame(&raw)
			if !fitsDelivery(transientMessageFromStored(row, &raw), view.note, limit) {
				return errDeliveryOverflow
			}
		}
		return nil
	}
}

func stampDeliveryRow(row api.Message, view toolPresentation, handle, content string, st *promptLoopTurnState) api.Message {
	if handle != "" {
		view.stamp(&row, handle, content)
	} else {
		view.frame(&row)
		if len(row.EvidenceHandles) > 0 {
			row.Content = prependEvidenceHandles(row.Content, row.EvidenceHandles)
			if row.ToolResult != nil {
				row.ToolResult.Content = row.Content
			}
		}
	}
	st.stateDeliveryCoverage(&row)
	return row
}

func appendDeliveryNote(row api.Message, note string) api.Message {
	row.Content += note
	if row.ToolResult != nil {
		result := *row.ToolResult
		result.Content = row.Content
		row.ToolResult = &result
	}
	return row
}

func projectedInvocationReceipt(tc api.ToolCall, run toolInvocation, settled invocation.Settlement) *api.InvocationReceipt {
	id := uuid.Nil.String()
	if run.receipt != nil && run.receipt.ID != "" {
		id = run.receipt.ID
	}
	return &api.InvocationReceipt{
		ID:               id,
		Tool:             tc.Name,
		ToolCallID:       tc.ID,
		Status:           settled.Status,
		Invoked:          settled.InvokedFact(),
		Failure:          settled.Failure,
		Isolation:        settled.Isolation,
		SourceRevision:   settled.SourceRevision,
		SourceRootDigest: settled.SourceRootDigest,
		SourceVerdict:    settled.SourceVerdict,
	}
}

func sampleDeliveryHandle(sess *api.Session, tc api.ToolCall, run toolInvocation) string {
	if run.captures.commandProgram != nil {
		return evidence.FormatHandle("command", 9999)
	}
	if sess == nil || !toolEvidenceEligible(run, tc.Name, tc.Args) {
		return ""
	}
	kind := evidence.ActiveBinding().ToolKindForArgs(tc.Name, tc.Args)
	if kind == "" {
		return ""
	}
	return evidence.FormatHandle(kind, 9999)
}

func deliveryCopy(msg *api.Message) api.Message {
	row := *msg
	if msg.ToolResult != nil {
		result := *msg.ToolResult
		if result.Visual != nil {
			visual := *result.Visual
			result.Visual = &visual
		}
		row.ToolResult = &result
	}
	return row
}

func fitsDelivery(row api.Message, note string, limit int) bool {
	return toolWireProjectionBytes(appendDeliveryNote(row, note)) <= limit
}
