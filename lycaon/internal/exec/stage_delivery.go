package exec

import (
	"context"
	"os/exec"

	"github.com/lycaon/lycaon/internal/confine"
)

func (p LaunchPlan) confirmStage(ctx context.Context, cmd *exec.Cmd, index int) error {
	if p.PrepareStage == nil && p.BeginWriteAccess == nil {
		return confine.ConfirmProcessLaunch(ctx, cmd)
	}
	var launch stageLaunch
	var settle func(bool)
	err := confine.ConfirmProcessLaunchWithDelivery(ctx, cmd, func(ctx context.Context) (confine.ProcessDelivery, error) {
		if p.PrepareStage != nil {
			delivery, err := p.PrepareStage(ctx, index)
			if err != nil {
				return nil, err
			}
			launch.delivery = delivery
		}
		if p.BeginWriteAccess != nil {
			settle = p.BeginWriteAccess(p.Confinement)
		}
		if settle == nil {
			return launch.delivery, nil
		}
		return &launch, nil
	})
	if settle != nil {
		settle(launch.mayHaveRun)
	}
	return err
}

// A failed acknowledgement still permits effects. A refused exec calls
// neither method, even if the helper already had a PID.
type stageLaunch struct {
	delivery   confine.ProcessDelivery
	mayHaveRun bool
}

func (l *stageLaunch) Commit(ctx context.Context) {
	l.mayHaveRun = true
	if l.delivery != nil {
		l.delivery.Commit(ctx)
	}
}

func (l *stageLaunch) Unconfirmed() {
	l.mayHaveRun = true
	if l.delivery != nil {
		l.delivery.Unconfirmed()
	}
}
