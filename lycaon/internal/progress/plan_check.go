package progress

import (
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
)

// OnReportTurn reports whether a turn on the surface writes the final report. It
// reads the surface catalog, so it is asked before a transaction.
func OnReportTurn(surface string) bool {
	return surfacecatalog.ExecutionMode(surface) == surfacecatalog.ExecutionModeWrapup
}

// checkPlan refuses a plan that a turn may not leave. The report turn may only
// close items.
func checkPlan(reportTurn bool, before, after []Row) error {
	if reportTurn {
		if id := beyondClosing(before, after); id != "" {
			return refuseItem(WriteReportTurn, id)
		}
	}
	// An item that was given up stays in the plan, so it takes no room.
	kept := 0
	for _, r := range after {
		if r.State != ProgressStateNA {
			kept++
		}
	}
	if kept > MaxAuthorProgressRows {
		return &WriteRefusal{Reason: WriteTooManyRows}
	}
	if len(before) == 0 && len(after) > 0 && OpenStepCount(after) == 0 {
		return &WriteRefusal{Reason: WriteNoOpenItem}
	}
	if id, found := firstPendingAfterOptional(after); found {
		return refuseItem(WritePendingAfterOptional, id)
	}
	return nil
}

func refuseItem(reason WriteRefusalReason, id string) error {
	number, err := ItemNumber(id)
	if err != nil {
		return err
	}
	return &WriteRefusal{Reason: reason, Number: number}
}

// beyondClosing returns the first item that before and after differ in other than
// by setting it to done or na. An item may bring its check when it closes, and
// keeps it afterwards.
func beyondClosing(before, after []Row) string {
	byID := func(rows []Row, id string) int {
		return slices.IndexFunc(rows, func(r Row) bool { return r.ID == id })
	}
	for _, now := range after {
		if byID(before, now.ID) < 0 {
			return now.ID
		}
	}
	for _, was := range before {
		if byID(after, was.ID) < 0 {
			return was.ID
		}
	}
	for i, now := range after {
		was := before[byID(before, now.ID)]
		if now.State == ProgressStateNA {
			was.skipCheck()
		}
		closed := now.State == ProgressStateDone || now.State == ProgressStateNA
		if before[i].ID != now.ID || now.Label != was.Label || now.State != was.State && !closed ||
			now.State == was.State && !reflect.DeepEqual(now.Verification, was.Verification) {
			return now.ID
		}
	}
	return ""
}
