package exec

import (
	"context"
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
)

func (p LaunchPlan) confirmStage(ctx context.Context, cmd *exec.Cmd, index int) error {
	if p.PrepareStage == nil {
		return confine.ConfirmProcessLaunch(ctx, cmd)
	}
	return confine.ConfirmProcessLaunchWithDelivery(ctx, cmd, func(ctx context.Context) (confine.ProcessDelivery, error) {
		return p.PrepareStage(ctx, index)
	})
}
