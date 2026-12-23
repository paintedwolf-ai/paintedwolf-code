package worker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whichever read of the worker fails, a tool that settles a result refuses and
// leaves the result as it was. Once every read answers, its receipt names the
// worker exactly when that worker stopped with work left.
func TestSettlingAResultReadsItsWorkerFirst(t *testing.T) {
	errUnreadable := errors.New("worker cannot be read")
	for _, toolName := range []string{"promote_overlay", "reject_overlay", ShelveOverlayTool} {
		for _, leg := range api.AllCompletionLegStatusValues() {
			t.Run(toolName+"/"+string(leg), func(t *testing.T) {
				h := overlayNewDispositionHarness(t, map[string][]byte{"a.go": []byte("package p\n")})
				h.leg = leg
				workerID, _, handle := h.createWorkerAndRound(t, "writer", "implementer", "write", "job-verdict",
					[]string{"a.go"}, map[string][]byte{"a.go": []byte("package p\n\nconst A = 1\n")})
				state := func() []workerrecords.Disposition {
					disps, err := h.records.Dispositions(t.Context(), h.coord, workerID)
					testutil.FailErr(t, "read dispositions", err)
					return disps
				}
				before := state()
				var receipt string
				for failing := 1; ; failing++ {
					reads := 0
					h.ops.Reader.Readiness = func(context.Context, workerrecords.Actor, string) (bool, error) {
						if reads++; reads == failing {
							return false, errUnreadable
						}
						return false, nil
					}
					out, err := h.runTool(t, toolName, "call-verdict", map[string]any{"overlay_id": handle, "reason": "later"})
					if reads < failing {
						testutil.FailErr(t, "settle with every read answered", err)
						receipt = out
						break
					}
					if after := state(); err == nil || !reflect.DeepEqual(before, after) {
						t.Fatalf("read %d of the worker failed: error %v, result %+v, was %+v", failing, err, after, before)
					}
				}
				if reflect.DeepEqual(before, state()) {
					t.Fatal("the result is not settled")
				}
				if strings.Contains(receipt, `"worker_stopped_with_work_left":true`) != leg.IsUnfinished() {
					t.Fatalf("receipt after a %s leg: %s", leg, receipt)
				}
			})
		}
	}
}
