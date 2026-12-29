package commandprogram

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestEntryRefusalsSettleWithoutDispatchOrSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		remove       func(*evalFixture)
		state        api.CommandProgramState
		status       int
	}{
		{"publication", "echo before; echo data > output", func(f *evalFixture) { f.log.bindings.Publication = nil }, "rejected", 2},
		{"input", "echo before; cat < input.txt", func(f *evalFixture) { f.log.bindings.Input = nil }, "rejected", 2},
		{"source", "echo before; source input.txt", func(f *evalFixture) { f.log.bindings.Sources = nil }, "rejected", 2},
		{"jobs", "echo before; echo later &", func(f *evalFixture) { f.ports.Supervision = nil }, "rejected", 2},
		{"binder", "echo before", func(f *evalFixture) { f.ports.Binder = nil }, "failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalFixture(t)
			tc.remove(f)
			outcome, err := f.run(t, t.Context(), tc.source)
			settlement := outcome.Settlement("fixture")
			if err == nil || outcome.Stop == nil || outcome.Status != tc.status || settlement.State != tc.state || settlement.Status == nil || *settlement.Status != tc.status || len(f.log.argv()) != 0 {
				t.Fatalf("entry failure became execution or success: %+v / %+v / %v", outcome, settlement, err)
			}
		})
	}
}
