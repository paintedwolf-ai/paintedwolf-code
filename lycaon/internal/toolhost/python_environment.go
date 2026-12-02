package toolhost

import (
	"context"
	"fmt"
	"maps"

	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
)

func (p *portablePythonRunner) guestEnvironment(ctx context.Context, tc tools.ToolContext, exported map[string]string) (map[string]string, error) {
	bindings, ok := toolexecution.SecretBindingsFrom(ctx)
	if !ok {
		var err error
		if load, attached := toolexecution.SecretBindingLoaderFrom(ctx); attached {
			bindings, err = load()
		} else {
			bindings, err = p.secrets.SecretBindings(ctx, tc.Identity.ProjectID, tc.ChatSessionID())
		}
		if err != nil {
			return nil, fmt.Errorf("load portable Python secret variables: %w", err)
		}
	}
	if len(bindings) == 0 {
		return exported, nil
	}
	env := make(map[string]string, len(bindings)+len(exported))
	for name, reference := range bindings {
		switch name {
		case "TMPDIR", "TEMP", "TMP", "PYTHONDONTWRITEBYTECODE", "PYTHONPATH", "PYTHONUSERBASE", "PYTHONSTARTUP":
			// The bootstrap sets or removes these names.
		default:
			env[name] = reference
		}
	}
	maps.Copy(env, exported)
	return env, nil
}
