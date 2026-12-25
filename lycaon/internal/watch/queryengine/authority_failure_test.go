package queryengine

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// failingSource fails the calls of one place while err returns an error.
type failingSource struct {
	*mockEvaluator
	err func(place string) error
}

func (f *failingSource) Authorize(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if err := f.err("readmit"); err != nil {
		return sqlshape.AuthorizerFacts{}, err
	}
	return f.mockEvaluator.Authorize(ctx, route, req)
}

func (f *failingSource) ValidateBasis(ctx context.Context, route RouteContext, snap EvalSnapshot) (bool, error) {
	if err := f.err("validate"); err != nil {
		return false, err
	}
	return f.mockEvaluator.ValidateBasis(ctx, route, snap)
}

// A source that cannot be asked never ends a watch, however long it lasts. Lost
// authority ends it at once. Whether a stored query may still be read has no
// other failure than these two, so any other error there is an outage.
func TestAuthorityOutageKeepsAWatchAndRevocationEndsIt(t *testing.T) {
	unserved := errors.New("no owner serves the relation")
	outage := fmt.Errorf("%w: store busy", ErrAuthorityOutage)
	for _, tc := range []struct {
		place  string
		outage error
	}{
		{"evaluate", outage}, {"validate", outage}, {"readmit", outage},
		{"readmit", &EvalError{Code: EvalErrBudget, Limit: "memory"}},
		{"readmit", context.DeadlineExceeded}, {"readmit", unserved},
	} {
		place := tc.place
		t.Run(fmt.Sprintf("%s/%v", place, tc.outage), func(t *testing.T) {
			var failure error
			revision := int64(1)
			clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
			mock := &mockEvaluator{
				validateOK: true,
				authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
					if errors.Is(failure, unserved) {
						return sqlshape.AuthorizerFacts{Compiled: true, Unserved: []string{"scan_findings"}}
					}
					return sqlshape.AuthorizerFacts{Compiled: true, Reads: []sqlshape.AuthorizerRead{{Schema: "main", Relation: "scan_findings", Column: "id"}}}
				},
			}
			mock.evalFn = func(RouteContext, *Subscription) (EvalSnapshot, error) {
				if place == "evaluate" && failure != nil {
					return EvalSnapshot{}, failure
				}
				pos := NewPositionVector()
				pos.Entries[StoreKey{Database: HostStoreDatabase, Store: "main", Table: "scan_findings"}] = revision
				snap := EvalSnapshot{Columns: []string{"id"}, Complete: true, Position: pos, WallClock: clk.Now()}
				if revision > 2 {
					snap.Rows = []Row{{Values: []sqlshape.ParamValue{sqlshape.TextParam("a")}}}
				}
				return snap, nil
			}
			var deliveries []DeliveryEnvelope
			eng := NewEngine(Config{
				Clock: clk, Catalog: baseCatalog(), KeyProvider: staticKeyProvider{key: []byte("k")},
				Evaluator: &failingSource{mockEvaluator: mock, err: func(at string) error {
					return map[bool]error{true: failure}[place == at && !errors.Is(failure, unserved)]
				}},
				LiveRouteResolver: func(_ context.Context, sub *Subscription) (RouteContext, error) {
					live := sub.Route
					live.VisibilityFingerprint = fmt.Sprint("v", revision)
					return live, nil
				},
				Arbiter: offeredTo(func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil }),
			})
			_, refusal, err := eng.Register(t.Context(), RegisterInput{
				WatchID: "w", Handle: "watch#1", Repeat: true,
				Route:   RouteContext{ProjectID: "p", SessionID: "s", OwnerID: "s", VisibilityFingerprint: "v1"},
				Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
			})
			if err != nil || refusal != nil {
				t.Fatalf("register: %v %v", refusal, err)
			}
			advance := func(steps int) {
				revision++
				// Another view has the stored query admitted again.
				eng.ReconsiderVisibility(t.Context())
				eng.SignalHostAdvance(db.WakeWorkRow{Store: "main", Table: "scan_findings"})
				for range steps {
					clk.Advance(retryDelays[len(retryDelays)-1])
					eng.StepScheduler(t.Context())
				}
			}
			failure = tc.outage
			advance(200)
			if sub, _ := eng.Subscription("w"); sub.State == StateTerminal {
				t.Fatalf("outage ended the watch: %s", sub.Terminal)
			}
			failure = nil
			advance(20)
			if len(deliveries) != 1 || len(deliveries[0].Rows) != 1 {
				t.Fatalf("after recovery: %+v", deliveries)
			}
			failure = fmt.Errorf("%w: session deleted", ErrAuthorityRevoked)
			advance(1)
			if sub, _ := eng.Subscription("w"); sub.State != StateTerminal || sub.Terminal != TerminalAuthorityLost {
				t.Fatalf("revoked watch = %s %s", sub.State, sub.Terminal)
			}
		})
	}
}
