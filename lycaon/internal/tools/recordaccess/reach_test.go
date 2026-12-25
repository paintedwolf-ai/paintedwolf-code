package recordaccess_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
)

// rules answers as approval rules that deny or ask about whole record kinds.
type rules struct {
	hitl.ApprovalGate
	denied, asked map[recordrelations.Kind]bool
}

func (r rules) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	switch kind := recordrelations.Kind(action.Resources.ApprovalSubject); {
	case r.denied[kind]:
		return &hitl.ApprovalResult{Denied: true}, nil
	case r.asked[kind]:
		return &hitl.ApprovalResult{Decision: &gate.Decision{}}, nil
	default:
		return nil, nil
	}
}

// Whether coordination is open is read only where something withholds the kind.
// Every kind is then granted, denied and asked about as if it were always read.
func TestOpenCoordinationIsReadOnlyWhereItDecides(t *testing.T) {
	ctx := t.Context()
	only := func(kinds ...recordrelations.Kind) map[recordrelations.Kind]bool {
		out := map[recordrelations.Kind]bool{}
		for _, k := range kinds {
			out[k] = true
		}
		return out
	}
	const coordination, session = recordrelations.CoordinationKind, recordrelations.SessionKind
	for _, granted := range [][]recordrelations.Kind{{session, coordination}, {session}} {
		boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "p", Records: granted}})
		for name, rule := range map[string]rules{
			"no rule":                {},
			"denies coordination":    {denied: only(coordination)},
			"asks about it":          {asked: only(coordination)},
			"denies another kind":    {denied: only(session)},
			"asks about another one": {asked: only(session)},
			"denies one, asks one":   {denied: only(session), asked: only(coordination)},
		} {
			withheld := len(granted) == 1 || rule.denied[coordination] || rule.asked[coordination]
			for _, open := range []bool{false, true} {
				reads := 0
				tc := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "coord", Agent: "p"},
					Host: tools.InvocationHost{RecordsApprovalGate: rule, CoordinationOpen: func(context.Context) (bool, error) {
						reads++
						return open, nil
					}},
				}
				got, err := recordaccess.Reach(ctx, tc, boundary)
				testutil.FailErr(t, name+": decide", err)
				top := recordaccess.Topology(tc)
				top.CoordinationOpen = open
				want, ok := boundary.RecordsReach(ctx, "coord", tc.ProfileID(), rule.denied, rule.asked, top)
				if !ok {
					t.Fatalf("%s: no reach", name)
				}
				if !reflect.DeepEqual(got.Kinds, want.Kinds) {
					t.Errorf("%s, granted %v, open %t: kinds %v, want %v", name, granted, open, got.Kinds, want.Kinds)
				}
				for _, kind := range recordrelations.Kinds() {
					if got.Readable(kind) != want.Readable(kind) || got.AllowedKind(kind) != want.AllowedKind(kind) ||
						got.NeedsApproval(kind) != want.NeedsApproval(kind) || got.DeniedKinds[kind] != want.DeniedKinds[kind] {
						t.Errorf("%s, granted %v, open %t: %s is decided as %+v, want %+v", name, granted, open, kind, got, want)
					}
				}
				if (reads > 0) != withheld || reads > 1 {
					t.Errorf("%s, granted %v: %d readings of the workers, withheld = %t", name, granted, reads, withheld)
				}
			}
		}
	}

	// Workers that cannot be read leave the kind undecided, which is no refusal.
	unread := errors.New("workers cannot be read")
	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: "p"}})
	_, err := recordaccess.Reach(ctx, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", Agent: "p"},
		Host: tools.InvocationHost{RecordsApprovalGate: rules{asked: only(coordination)}, CoordinationOpen: func(context.Context) (bool, error) {
			return false, unread
		}},
	}, boundary)
	if !errors.Is(err, unread) {
		t.Fatalf("a failed reading of the workers decides: %v", err)
	}
}
