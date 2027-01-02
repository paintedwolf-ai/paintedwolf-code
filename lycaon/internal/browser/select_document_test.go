package browser

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// An option is chosen only on the document its select was found in.
func TestSelectActsOnTheDocumentItsTargetWasFoundIn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		protocol := &pageProtocol{document: "first"}
		pool := protocolPool(t, protocol)
		var calls []string
		protocol.driver = func(method, _ string) (any, error) {
			if method != "awaitSelect" && method != "select" {
				return nil, nil
			}
			calls = append(calls, method+" on "+protocol.document)
			if len(calls) == 1 {
				// The page moves on just after the select was found.
				protocol.document = "second"
			}
			return nil, nil
		}
		held, err := OpenHeld(t.Context(), pool, OpenOpts{ProjectDir: protocolProject(t)})
		testutil.FailErr(t, "open page", err)
		defer func() { _ = held.Close(t.Context()) }()
		_, err = held.Act(t.Context(), []CaptureAction{{Type: "select", ActionLocator: ActionLocator{Selector: "#plan"}, Value: "pro"}}, nil)
		testutil.FailErr(t, "select", err)
		if want := []string{"awaitSelect on first", "awaitSelect on second", "select on second"}; !slices.Equal(calls, want) {
			t.Fatalf("driver calls = %v, want %v", calls, want)
		}

		calls = calls[:0]
		_, err = driverAct(held.Page, "first", "select", map[string]any{"value": "pro"})
		var sent inputSentError
		if !errors.Is(err, errDocumentReplaced) || errors.As(err, &sent) || len(calls) != 0 {
			t.Fatalf("act on a replaced document: err = %v, calls = %v, want it refused before anything was sent", err, calls)
		}
	})
}
