package orchestration

import (
	"fmt"

	"github.com/lycaon/lycaon/pkg/api"
)

func workflowStatusPhase(run *api.WorkflowRun) (phase string, terminal bool, err error) {
	switch {
	case run.Status.IsTerminal():
		return string(run.Status), true, nil
	case run.Status.IsActive():
		return run.CurrentPhase, false, nil
	default:
		return "", false, fmt.Errorf("orchestration: unknown workflow run status %q", run.Status)
	}
}
