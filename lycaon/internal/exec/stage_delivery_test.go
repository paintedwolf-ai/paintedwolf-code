package exec

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestNativeStageRequiresConfirmedExec(t *testing.T) {
	for _, stop := range []int{0, 1, 2} {
		plan := HostLaunch("stage accounting test")
		var prepared, acknowledged []int
		refusal := errors.New("fixture gate closed")
		plan.PrepareStage = func(_ context.Context, i int) (func(), error) {
			prepared = append(prepared, i)
			if i == stop {
				return nil, refusal
			}
			return func() { acknowledged = append(acknowledged, i) }, nil
		}
		_, err := RunPipeline(t.Context(), []Stage{{Name: "true"}, {Name: "true"}}, ExecOpts{Launch: plan, Dir: t.TempDir()})
		if stop < 2 && !errors.Is(err, refusal) || stop == 2 && err != nil {
			t.Fatalf("stage %d: %v", stop, err)
		}
		indexes := []int{0, 1}
		if !slices.Equal(acknowledged, indexes[:stop]) || !slices.Equal(prepared, indexes[:min(stop+1, 2)]) {
			t.Fatalf("stage %d: prepared %v acknowledged %v", stop, prepared, acknowledged)
		}
	}
}
