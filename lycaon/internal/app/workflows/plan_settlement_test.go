package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type settlerFunc func(paths []string) error

func (f settlerFunc) Settle(_ context.Context, _ string, paths ...string) error { return f(paths) }

func TestACallIsRefusedWithTheFactsOfTheUnfinishedMove(t *testing.T) {
	move := &blueprint.UnfinishedMoveError{From: "old.md", To: "new.md", Occupied: true, Cause: errors.New("records refused")}
	err := PlanSettlement(settlerFunc(func(paths []string) error {
		if len(paths) != 0 {
			t.Fatalf("settled only %v, want every plan of the project", paths)
		}
		return move
	}))(t.Context(), "project")
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.PlanMoveUnfinished {
		t.Fatalf("refusal = %v", err)
	}
	for key, want := range map[string]any{
		"plan_path": move.To, "plan_expected_path": move.From, "plan_path_occupied": true, "reason": "records refused",
	} {
		if reject.Data[key] != want {
			t.Errorf("%s = %v, want %v", key, reject.Data[key], want)
		}
	}
}
