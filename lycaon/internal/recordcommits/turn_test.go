package recordcommits_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func turnEnd(name string, turn api.TurnEffectKind) []recordrelations.WriteRequest {
	requests := atEnd(name)
	requests[0].Turn = turn
	return requests
}

// At most one row of a call ends or parks its turn. It stands alone in its
// commit, nothing is written after it, and of two that are both sent neither
// takes effect, however the call ends.
func TestOneRowDecidesTheTurnOfItsCall(t *testing.T) {
	question, result := turnEnd("question", api.TurnEffectKindParks), turnEnd("result", api.TurnEffectKindEnds)
	for _, c := range []struct {
		name    string
		commits [][]recordrelations.WriteRequest
		// refused is the answer to the last commit.
		refused policycode.Code
		applied []string
	}{
		{"alone", [][]recordrelations.WriteRequest{question}, policycode.Code{}, []string{"question"}},
		{"after another change", [][]recordrelations.WriteRequest{finding("said"), question}, policycode.Code{}, []string{"said", "question"}},
		{"with another change", [][]recordrelations.WriteRequest{slices.Concat(finding("said"), question)}, policycode.RecordTurnEndNotAlone, nil},
		{"with another of its kind", [][]recordrelations.WriteRequest{slices.Concat(question, result)}, policycode.RecordTurnEndNotAlone, nil},
		{"before another change", [][]recordrelations.WriteRequest{question, finding("said")}, policycode.RecordAfterTurnEnd, []string{"question"}},
		{"before another of its kind", [][]recordrelations.WriteRequest{question, result}, policycode.RecordTurnEndRepeated, nil},
	} {
		for _, restart := range []bool{false, true} {
			name := c.name + "/call ends"
			if restart {
				name = c.name + "/host stops first"
			}
			t.Run(name, func(t *testing.T) {
				b := recordcommitstest.New(t, "s")
				call := b.Store.Begin("s", "call", "worker")
				for i, requests := range c.commits {
					p, err := call.Propose(t.Context(), string(rune('a'+i)), requests, recordcommits.Admission{})
					if err == nil {
						_, err = call.Commit(t.Context(), p)
					}
					var refused *recordrelations.RequestRefusedError
					want := i == len(c.commits)-1 && !c.refused.IsZero()
					if errors.As(err, &refused) != want || (err != nil) != want || want && refused.Code != c.refused {
						t.Fatalf("commit %d: %v, want %q", i, err, c.refused)
					}
				}
				if restart {
					b.Open()
					testutil.FailErr(t, "recover", b.Store.RecoverAll(t.Context()))
				} else {
					_, err := call.End(t.Context())
					testutil.FailErr(t, "end", err)
				}
				got := slices.Concat(b.Effects(recordcommitstest.Findings, ""), b.Effects(recordcommitstest.Resources, ""))
				if !slices.Equal(got, c.applied) || len(b.Unsettled()) != 0 {
					t.Fatalf("applied %v, want %v; unsettled %v", got, c.applied, b.Unsettled())
				}
			})
		}
	}
}

// Nobody is asked to approve a row that the call can no longer write, and two
// commits that were both approved are still judged when they apply.
func TestTheTurnIsJudgedBeforeAndAfterApproval(t *testing.T) {
	b := recordcommitstest.New(t, "s")
	call := b.Store.Begin("s", "call", "worker")
	first, err := call.Propose(t.Context(), "first", turnEnd("first", api.TurnEffectKindParks), recordcommits.Admission{})
	testutil.FailErr(t, "propose the first", err)
	second, err := call.Propose(t.Context(), "second", turnEnd("second", api.TurnEffectKindEnds), recordcommits.Admission{})
	testutil.FailErr(t, "propose the second", err)
	_, err = call.Commit(t.Context(), first)
	testutil.FailErr(t, "commit the first", err)
	var refused *recordrelations.RequestRefusedError
	if _, err := call.Commit(t.Context(), second); !errors.As(err, &refused) || refused.Code != policycode.RecordTurnEndRepeated {
		t.Fatalf("second commit: %v", err)
	}
	_, err = call.End(t.Context())
	testutil.FailErr(t, "end", err)
	if got := b.Effects(recordcommitstest.Resources, ""); len(got) != 0 {
		t.Fatalf("applied %v", got)
	}

	later := b.Store.Begin("s", "later", "worker")
	p, err := later.Propose(t.Context(), "row", turnEnd("row", api.TurnEffectKindParks), recordcommits.Admission{})
	testutil.FailErr(t, "propose", err)
	_, err = later.Commit(t.Context(), p)
	testutil.FailErr(t, "commit", err)
	_, err = later.Propose(t.Context(), "asks", finding("late"), recordcommits.Admission{
		Approve: func(context.Context, []recordrelations.WriteRequest, recordcommits.Answered) error {
			t.Error("a person was asked about a change that cannot be made")
			return nil
		},
	})
	if !errors.As(err, &refused) || refused.Code != policycode.RecordAfterTurnEnd {
		t.Fatalf("late change: %v", err)
	}
}

// A row whose effect lies outside the database is refused with any other
// change beside it, and neither is applied.
func TestARowThatCannotBeTakenBackStandsAlone(t *testing.T) {
	save := finding("save")
	save[0].Operation = "workflow_saves.insert"
	for name, c := range map[string]struct {
		requests []recordrelations.WriteRequest
		applied  []string
	}{
		"alone":          {save, []string{"save"}},
		"before another": {slices.Concat(save, finding("said")), nil},
		"after another":  {slices.Concat(finding("said"), save), nil},
		"two of them":    {slices.Concat(save, save), nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := recordcommitstest.New(t, "s")
			call := b.Store.Begin("s", "call", "worker")
			p, err := call.Propose(t.Context(), "a", c.requests, recordcommits.Admission{})
			if err == nil {
				_, err = call.Commit(t.Context(), p)
			}
			var refused *recordrelations.RequestRefusedError
			if c.applied == nil && (!errors.As(err, &refused) || refused.Code != policycode.RecordChangeNotAlone) || c.applied != nil && err != nil {
				t.Fatalf("commit: %v", err)
			}
			if got := b.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, c.applied) {
				t.Fatalf("applied %v, want %v", got, c.applied)
			}
		})
	}
}
