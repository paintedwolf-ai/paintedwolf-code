package workeradmission

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/pkg/api"
)

// The rejected worker's profile is occurrence data. The coordinator reader's
// profile is projected independently from its own request.
const rejectedWorkerMutationFact = "profile_mutation_capable"

// RequireAskReadScope checks the profile and the resolved work scope together.
func RequireAskReadScope(tool string, mutationCapable, known bool, scope api.TaskScope) error {
	scope = scope.Normalized()
	if !known || mutationCapable {
		return &toolrejection.ToolReject{
			Code: policycode.SessionAskModeActive,
			Data: map[string]any{"tool": tool, "reason": "mutating_profile", rejectedWorkerMutationFact: true, "scope_mode": string(scope.Mode)},
		}
	}
	if scope.Mode != api.TaskScopeModeRead || scope.BaseOverlayID != "" {
		return &toolrejection.ToolReject{
			Code: policycode.SessionAskModeActive,
			Data: map[string]any{"tool": tool, "reason": "write_scope", rejectedWorkerMutationFact: false, "scope_mode": string(scope.Mode)},
		}
	}
	return nil
}
