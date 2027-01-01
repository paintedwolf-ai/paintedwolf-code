package inputs

import (
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// parseSecretInputSpec reads how a secret is to be stored. It never holds a value.
func parseSecretInputSpec(raw any) (*workflowdef.SecretInputSpec, error) {
	if raw == nil {
		return nil, nil
	}
	value, ok := raw.(map[string]any)
	if !ok {
		return nil, &toolrejection.ToolReject{Code: policycode.AskUserSecretMetadataInvalid, Data: map[string]any{"field": "secret"}}
	}
	spec := &workflowdef.SecretInputSpec{
		Name:     strings.TrimSpace(runstate.StringValue(value["name"])),
		Variable: strings.TrimSpace(runstate.StringValue(value["variable"])),
		Purpose:  strings.TrimSpace(runstate.StringValue(value["purpose"])),
		Scope:    strings.TrimSpace(runstate.StringValue(value["scope"])),
	}
	switch n := value["agent_use_ttl_seconds"].(type) {
	case float64:
		if math.Trunc(n) != n || n < 0 || n > float64(maxAskSecretAgentUseLifetimeSeconds) {
			return nil, &toolrejection.ToolReject{Code: policycode.AskUserSecretMetadataInvalid, Data: map[string]any{"field": "secret.agent_use_ttl_seconds"}}
		}
		spec.AgentUseTTLSeconds = int64(n)
	case int:
		spec.AgentUseTTLSeconds = int64(n)
	case int64:
		spec.AgentUseTTLSeconds = n
	case nil:
	default:
		return nil, &toolrejection.ToolReject{Code: policycode.AskUserSecretMetadataInvalid, Data: map[string]any{"field": "secret.agent_use_ttl_seconds"}}
	}
	return spec, nil
}
