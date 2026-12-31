package promptloop

import (
	"errors"

	"github.com/lycaon/lycaon/internal/evidence"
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
		row := deliveryCopy(stored)
		view.stamp(&row, handle, patched)
		st.stateDeliveryCoverage(&row)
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
	row.Content += note
	if row.ToolResult != nil {
		result := *row.ToolResult
		result.Content = row.Content
		row.ToolResult = &result
	}
	return toolWireProjectionBytes(row) <= limit
}
