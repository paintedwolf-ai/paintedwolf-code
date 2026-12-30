package mcp

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func mcpDefinitionUnavailable(providerID, toolName string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code:        policycode.McpConsentStateUnavailable,
		MCPServerID: providerID,
		Data:        map[string]any{"provider": providerID, "tool": toolName},
	}
}

func mcpDefinitionChanged(providerID, toolName string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code:        policycode.McpConsentStateUnavailable,
		MCPServerID: providerID,
		Data: map[string]any{
			"provider": providerID,
			"tool":     toolName,
			"reason":   "definition_changed",
		},
	}
}

func mcpToolRemoved(providerID, toolName string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code:        policycode.McpConsentStateUnavailable,
		MCPServerID: providerID,
		Data: map[string]any{
			"provider": providerID,
			"tool":     toolName,
			"reason":   "tool_removed",
		},
	}
}

func askModeMCPReadOnlyReject(providerID, toolName string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code:        policycode.SessionAskModeActive,
		MCPServerID: providerID,
		Data: map[string]any{
			"tool":     QualifiedToolName(providerID, toolName),
			"provider": providerID,
			"reason":   "mcp_read_only_required",
			"missing":  true,
		},
	}
}

// Compare the scoped live definition to the registry generation held by dispatch.
func (r *ToolCalls) verifyAskDefinition(ctx context.Context, scope CallScope, entry MCPProviderEntry, name string) (ProviderSession, error) {
	r.Tools.mu.RLock()
	registered := r.Tools.toolDefs[entry.ID]
	index := slices.IndexFunc(registered, func(def sanitizedToolDefinition) bool { return def.Name == name })
	var expected sanitizedToolDefinition
	if index >= 0 {
		expected = registered[index]
	}
	r.Tools.mu.RUnlock()
	if !expected.ReadOnly {
		return nil, askModeMCPReadOnlyReject(entry.ID, name)
	}
	want, err := toolDefinitionFingerprint(expected)
	if err != nil {
		return nil, mcpDefinitionUnavailable(entry.ID, name)
	}
	session, err := r.Connections.ensureSession(ctx, scope, entry)
	if err != nil {
		return nil, err
	}
	available, err := session.ListTools(ctx)
	if err != nil {
		r.Connections.evictDeadSession(scope, entry.ID, session, err)
		return nil, err
	}
	for _, tool := range available {
		if tool == nil || tool.Name != name {
			continue
		}
		observed := sanitizeToolDefinition(tool)
		if !observed.ReadOnly {
			return nil, askModeMCPReadOnlyReject(entry.ID, name)
		}
		got, err := toolDefinitionFingerprint(observed)
		if err != nil {
			return nil, mcpDefinitionUnavailable(entry.ID, name)
		}
		if got != want {
			return nil, mcpDefinitionChanged(entry.ID, name)
		}
		if err := r.Tools.acceptToolDefinition(entry.ID, name); err == nil {
			return session, nil
		}
		return nil, mcpDefinitionUnavailable(entry.ID, name)
	}
	return nil, mcpToolRemoved(entry.ID, name)
}
