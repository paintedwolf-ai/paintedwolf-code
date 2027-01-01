package recordcommits_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

type answering struct {
	recordcommits.Service
	act recordcommits.Act
}

func (a answering) Act(recordrelations.WriteRequest) (recordcommits.Act, error) { return a.act, nil }

// A service that does not say what its request does is an error, never a
// request that nobody has to approve.
func TestARequestWithoutAnActIsAnError(t *testing.T) {
	for _, c := range []struct {
		name    string
		act     recordcommits.Act
		refused bool
	}{
		{name: "stated", act: recordcommits.Act{Args: map[string]any{}}},
		{name: "not stated", refused: true},
		{name: "files alone", act: recordcommits.Act{Files: []recordcommits.ActFile{{Path: "a", Write: true}}}, refused: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := recordcommitstest.New(t, "s")
			b.Services = map[string]recordcommits.Service{"answering": answering{act: c.act}}
			b.Open()
			if _, err := b.Store.Act(recordrelations.WriteRequest{Service: "answering"}); (err != nil) != c.refused {
				t.Fatalf("judged with %v", err)
			}
		})
	}
}
