package queryengine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// failingBasis fails basis validation while err returns one.
type failingBasis struct {
	*mockEvaluator
	err func() error
}

func (f *failingBasis) ValidateBasis(ctx context.Context, route RouteContext, snap EvalSnapshot) (bool, error) {
	if err := f.err(); err != nil {
		return false, err
	}
	return f.mockEvaluator.ValidateBasis(ctx, route, snap)
}

// An unreachable source never ends a watch, however long it lasts. Lost
// authority ends it at once.
func TestAuthorityOutageKeepsAWatchAndRevocationEndsIt(t *testing.T) {
	for _, place := range []string{"evaluate", "validate"} {
		t.Run(place, func(t *testing.T) {
			var failure error
			revision := int64(1)
			clk := &manualClock{now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
			mock := &mockEvaluator{
				validateOK: true,
				authFn: func(RouteContext, sqlshape.AnalyzeRequest) sqlshape.AuthorizerFacts {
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
				Evaluator:  &failingBasis{mockEvaluator: mock, err: func() error { return map[bool]error{true: failure}[place == "validate"] }},
				OnDelivery: func(env DeliveryEnvelope) error { deliveries = append(deliveries, env); return nil },
			})
			_, refusal, err := eng.Register(t.Context(), RegisterInput{
				WatchID: "w", Handle: "watch#1", Repeat: true,
				Route:   RouteContext{ProjectID: "p", SessionID: "s", OwnerID: "s", VisibilityFingerprint: "v"},
				Request: sqlshape.AnalyzeRequest{SQL: "SELECT id FROM scan_findings", Mode: sqlshape.ModeSatisfied},
			})
			if err != nil || refusal != nil {
				t.Fatalf("register: %v %v", refusal, err)
			}
			advance := func(steps int) {
				revision++
				eng.SignalHostAdvance(db.WakeWorkRow{Store: "main", Table: "scan_findings", AdvanceKind: string(AdvanceData), Revision: revision})
				for range steps {
					clk.Advance(retryDelays[len(retryDelays)-1])
					eng.StepScheduler(t.Context())
				}
			}
			failure = fmt.Errorf("%w: store busy", ErrAuthorityOutage)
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
