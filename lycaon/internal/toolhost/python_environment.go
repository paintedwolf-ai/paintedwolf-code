package toolhost

import (
	"context"
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func guestEnvironment(ctx context.Context, secrets *toolexecution.Secrets, tc tools.ToolContext, exported map[string]string) (map[string]string, error) {
	bindings, ok := toolexecution.SecretBindingsFrom(ctx)
	if !ok {
		var err error
		if load, attached := toolexecution.SecretBindingLoaderFrom(ctx); attached {
			bindings, err = load()
		} else {
			bindings, err = secrets.SecretBindings(ctx, tc.Identity.ProjectID, tc.ChatSessionID())
		}
		var outage *toolexecution.SecretBindingStoreError
		if errors.As(err, &outage) {
			return nil, &toolrejection.ToolReject{Code: policycode.SecretStoreUnavailable, BeforeEffect: true}
		}
		if err != nil {
			return nil, err
		}
	}
	if len(bindings) == 0 {
		return exported, nil
	}
	env := make(map[string]string, len(bindings)+len(exported))
	for name, reference := range bindings {
		if !pythonruntime.OwnsEnvironmentName(name) {
			env[name] = reference
		}
	}
	maps.Copy(env, exported)
	return env, nil
}
