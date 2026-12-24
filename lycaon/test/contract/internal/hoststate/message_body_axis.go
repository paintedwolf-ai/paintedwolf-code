package hoststate

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// MessageBodySizeBand classifies a worker message's framed size relative to
// workerrecords.MaxMessageBodyBytes.
type MessageBodySizeBand string

const (
	MessageBodyAtLimit    MessageBodySizeBand = "at_limit"
	MessageBodyAboveLimit MessageBodySizeBand = "above_limit"
)

// MessageBodySizeSpec pairs a body-size band with its framed byte count and
// whether it exceeds workerrecords.MaxMessageBodyBytes.
type MessageBodySizeSpec struct {
	Band      MessageBodySizeBand
	Bytes     int
	OverLimit bool
}

// MessageBodySizeBands enumerates the closed framed-size boundary axis derived
// from workerrecords.MaxMessageBodyBytes.
func MessageBodySizeBands() []MessageBodySizeSpec {
	return []MessageBodySizeSpec{
		{Band: MessageBodyAtLimit, Bytes: workerrecords.MaxMessageBodyBytes, OverLimit: false},
		{Band: MessageBodyAboveLimit, Bytes: workerrecords.MaxMessageBodyBytes + 1, OverLimit: true},
	}
}

// MessageSendToolSpec identifies a worker-message send tool derived from the
// compiled WORKER_MESSAGE_TOO_LARGE policy rule and its bundled tool schema.
type MessageSendToolSpec struct {
	Tool  string
	Role  string
	Field string
}

// DeriveMessageSendTools discovers every send tool governed by
// WORKER_MESSAGE_TOO_LARGE from the compiled OAR rule's selector.tools, its
// reader role from toolcontract, and its message-body property from schemas.
func DeriveMessageSendTools(rules *oar.RuleSet, schemas *toolschema.Config) ([]MessageSendToolSpec, error) {
	if rules == nil || schemas == nil {
		return nil, fmt.Errorf("rules and schemas are required to derive message send tools")
	}
	var toolNames []string
	for _, r := range rules.All() {
		if r != nil && r.ID == policycode.WorkerMessageTooLarge.String() {
			toolNames = append(toolNames, r.Tools()...)
		}
	}
	slices.Sort(toolNames)
	toolNames = slices.Compact(toolNames)
	if len(toolNames) == 0 {
		return nil, fmt.Errorf("no tools declared in %s selector.tools", policycode.WorkerMessageTooLarge.String())
	}
	out := make([]MessageSendToolSpec, 0, len(toolNames))
	for _, name := range toolNames {
		role := "coordinator"
		if contract, ok := toolcontract.Lookup(name); ok && contract.SessionScope == toolcontract.SessionScopeWorkerChild {
			role = "worker"
		}
		field, err := deriveMessageBodyField(schemas, name)
		if err != nil {
			return nil, err
		}
		out = append(out, MessageSendToolSpec{Tool: name, Role: role, Field: field})
	}
	return out, nil
}

func deriveMessageBodyField(schemas *toolschema.Config, toolName string) (string, error) {
	def, ok := schemas.Tools[toolName]
	if !ok {
		return "", fmt.Errorf("tool %q missing from bundled schemas", toolName)
	}
	props, _ := def.Schema["properties"].(map[string]any)
	reqRaw, _ := def.Schema["required"].([]any)
	var candidates []string
	for _, item := range reqRaw {
		propName, _ := item.(string)
		if propName == "" || propName == "worker" {
			continue
		}
		prop, _ := props[propName].(map[string]any)
		if typ, _ := prop["type"].(string); typ == "string" {
			candidates = append(candidates, propName)
		}
	}
	if len(candidates) != 1 {
		return "", fmt.Errorf("tool %q expected 1 required string body property, found %v", toolName, candidates)
	}
	return candidates[0], nil
}
