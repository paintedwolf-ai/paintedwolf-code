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

// A request goes past the approval rules only when its operation is declared to
// stand for no tool and its service says why. A service can neither excuse a
// declared call nor make up one.
func TestNoAnswerIsNotAnUnjudgedRequest(t *testing.T) {
	args := map[string]any{"summary": "s"}
	for _, c := range []struct {
		name, declared string
		act            recordcommits.Act
		tool           string
		refused        bool
	}{
		{name: "a declared call", declared: "record_finding", act: recordcommits.Act{Args: args}, tool: "record_finding"},
		{name: "no call, with the reason", act: recordcommits.Act{Unjudged: "no tool does this"}},
		{name: "no answer", declared: "record_finding", refused: true},
		{name: "no answer and no tool", refused: true},
		{name: "a call that nobody declared", act: recordcommits.Act{Args: args}, refused: true},
		{name: "a declared call that the service excuses", declared: "record_finding", act: recordcommits.Act{Unjudged: "not this time"}, refused: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := recordcommitstest.New(t, "s")
			b.Services = map[string]recordcommits.Service{"answering": answering{act: c.act}}
			b.Open()
			tool, _, err := b.Store.Act(recordrelations.WriteRequest{Service: "answering", Tool: c.declared})
			if tool != c.tool || (err != nil) != c.refused {
				t.Fatalf("judged as %q, %v", tool, err)
			}
		})
	}
}
