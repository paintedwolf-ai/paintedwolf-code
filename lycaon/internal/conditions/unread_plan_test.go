package conditions_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A plan that cannot be read answers no condition that depends on it, and a
// project without a plan answers each one.
func TestAnUnreadPlanAnswersNoCondition(t *testing.T) {
	unread := errors.New("plan cannot be read")
	var readErr error
	read := 0
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		BlueprintContent: func(context.Context, string, string) (string, error) { read++; return "", readErr },
	})
	testutil.FailErr(t, "build conditions registry", err)
	asked := 0
	for _, id := range reg.ExactNames() {
		ec := conditions.EvalContext{Ctx: t.Context(), BlueprintPath: "plan.md", Vars: map[string]any{"gates": map[string]any{"human_approval": true}}}
		read, readErr = 0, nil
		if _, err := reg.Evaluate(id, ec); err != nil || read == 0 {
			continue
		}
		asked++
		readErr = unread
		if met, err := reg.Evaluate(id, ec); met || !errors.Is(err, unread) {
			t.Errorf("%s of an unread plan = %v, %v", id, met, err)
		}
	}
	if asked == 0 {
		t.Fatal("no condition read the plan")
	}
}
