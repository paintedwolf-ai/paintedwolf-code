package recordcommits_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// observed is a service that keeps what the store gave it.
type observed struct {
	recordcommits.Service
	refuse  error
	closed  error
	applied []recordrelations.WriteRequest
	// approval is the one the commit of the applied requests named.
	approval string
	gate     bool
	reserved bool
	woken    []recordcommits.RowResult
	t        *testing.T
}

func (o *observed) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	if !o.gate {
		o.t.Error("rows changed outside the gate")
	}
	if !o.reserved {
		o.t.Error("rows changed without what the service reserves")
	}
	o.applied = append(o.applied, requests...)
	o.approval = c.Approval
	if o.refuse != nil {
		return nil, o.refuse
	}
	return o.Service.Apply(ctx, tx, c, requests)
}

func (o *observed) Enter(context.Context, recordcommits.Commit, []recordrelations.WriteRequest) (func(), error) {
	if o.gate {
		o.t.Error("entered the gate twice")
	}
	if o.closed != nil {
		return nil, o.closed
	}
	o.gate = true
	return func() { o.gate = false }, nil
}

func (o *observed) Reserve(context.Context, recordcommits.Commit, []recordrelations.WriteRequest) (func(), error) {
	if o.reserved {
		o.t.Error("reserved twice")
	}
	o.reserved = true
	return func() { o.reserved = false }, nil
}

func (o *observed) Committed(_ context.Context, _ recordcommits.Commit, rows []recordcommits.RowResult) {
	if o.gate {
		o.t.Error("woken inside the gate")
	}
	if o.reserved {
		o.t.Error("woken before the reservation ended")
	}
	o.woken = append(o.woken, rows...)
}

func preparedBy(p recordcommits.Preparer) recordcommits.Admission {
	return recordcommits.Admission{Admit: func(context.Context, []recordrelations.WriteRequest) (map[string]recordcommits.Preparer, error) {
		return map[string]recordcommits.Preparer{recordcommitstest.Findings: p}, nil
	}}
}

// numbering completes each request with a value it never gives twice.
type numbering struct{ n int }

func (p *numbering) Prepare(_ context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i := range requests {
		p.n++
		out[i], _ = json.Marshal(p.n)
	}
	return out, nil
}

// routes are the ways a proposal reaches its service.
var routes = map[string]func(t *testing.T, b *recordcommitstest.Bench, call *recordcommits.Call, p *recordcommits.Proposal) error{
	"direct": func(t *testing.T, _ *recordcommitstest.Bench, call *recordcommits.Call, p *recordcommits.Proposal) error {
		_, err := call.Commit(t.Context(), p)
		return err
	},
	"after a root": func(t *testing.T, _ *recordcommitstest.Bench, call *recordcommits.Call, p *recordcommits.Proposal) error {
		pending, err := call.Prepare(t.Context(), p, "root", 1)
		if err != nil {
			return err
		}
		r, err := pending.Finish(t.Context(), recordcommits.RootCommitted)
		return errors.Join(err, r.Err())
	},
	"recovery": func(t *testing.T, b *recordcommitstest.Bench, call *recordcommits.Call, p *recordcommits.Proposal) error {
		pending, err := call.Prepare(t.Context(), p, "root", 1)
		if err != nil {
			return err
		}
		pending.Release()
		return b.NewStore().Recover(t.Context(), "s")
	},
}

func committedRoot(context.Context) (recordcommits.RootVerdict, error) {
	return recordcommits.RootCommitted, nil
}

// On every route a service applies the rows that the approval was shown, in the
// form that was prepared after it, inside its gate. It learns which approval it
// was, and is woken once for the rows that changed.
func TestWhatIsApprovedIsWhatIsApplied(t *testing.T) {
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			b := recordcommitstest.New(t, "s")
			b.Roots = scriptedRoot(committedRoot)
			var seen *observed
			b.Serve = func(name string, base recordcommits.Service) recordcommits.Service {
				if name == recordcommitstest.Findings {
					if seen == nil {
						seen = &observed{t: t}
					}
					seen.Service = base
					return seen
				}
				return base
			}
			b.Open()
			call := b.Store.Begin("s", "call", "worker")
			admission := preparedBy(&numbering{})
			var shown []recordrelations.WriteRequest
			admission.Approve = func(ctx context.Context, _ []recordrelations.WriteRequest, answered recordcommits.Answered) (err error) {
				shown, err = answered(ctx, "approval-1")
				return err
			}
			p, err := call.Propose(t.Context(), "op", slices.Concat(finding("one"), finding("two")), admission)
			testutil.FailErr(t, "propose", err)
			testutil.FailErr(t, name, route(t, b, call, p))
			if !reflect.DeepEqual(seen.applied, shown) {
				t.Fatalf("applied %+v, want %+v", seen.applied, shown)
			}
			if seen.approval != "approval-1" {
				t.Fatalf("applied under approval %q", seen.approval)
			}
			if len(seen.woken) != 2 || seen.woken[0].RowID != "one" || seen.woken[1].RowID != "two" {
				t.Fatalf("woken for %+v", seen.woken)
			}
		})
	}
}

// A refusal keeps its code, its facts and its row on every route, and the
// commit changes nothing.
func TestCodedRefusalSurvivesItsRecord(t *testing.T) {
	want := &recordrelations.RequestRefusedError{
		Relation: recordrelations.SharedFindings, Position: 2, Code: policycode.ToolArgsInvalid,
		Data: map[string]any{"limit": int64(4), "names": []any{"a", int64(2)}},
	}
	for name, route := range routes {
		for by, seen := range map[string]*observed{"service": {refuse: want}, "gate": {closed: want}} {
			if name == "recovery" && by == "gate" {
				// The gate refused before anything was stored.
				continue
			}
			t.Run(name+"/"+by, func(t *testing.T) {
				seen.t = t
				b := recordcommitstest.New(t, "s")
				b.Roots = scriptedRoot(committedRoot)
				b.Serve = func(name string, base recordcommits.Service) recordcommits.Service {
					if name == recordcommitstest.Findings {
						seen.Service = base
						return seen
					}
					return base
				}
				b.Open()
				call := b.Store.Begin("s", "call", "worker")
				p, err := call.Propose(t.Context(), "op", slices.Concat(finding("one"), finding("two")), recordcommits.Admission{})
				testutil.FailErr(t, "propose", err)
				err = route(t, b, call, p)
				if name == "recovery" {
					testutil.FailErr(t, name, err)
					if b.Records("op") != 1 || len(b.Unsettled()) != 0 {
						t.Fatalf("unsettled %v", b.Unsettled())
					}
				} else {
					var got *recordrelations.RequestRefusedError
					if !errors.As(err, &got) || !reflect.DeepEqual(got, want) {
						t.Fatalf("refused with %#v", err)
					}
				}
				if got := b.Effects(recordcommitstest.Findings, ""); len(got) != 0 || len(seen.woken) != 0 {
					t.Fatalf("a refused commit applied %v and woke %v", got, seen.woken)
				}
			})
		}
	}
	raw, err := json.Marshal(want)
	testutil.FailErr(t, "store", err)
	var stored recordrelations.RequestRefusedError
	testutil.FailErr(t, "restore", json.Unmarshal(raw, &stored))
	if !reflect.DeepEqual(&stored, want) {
		t.Fatalf("restored %#v", stored)
	}
}
