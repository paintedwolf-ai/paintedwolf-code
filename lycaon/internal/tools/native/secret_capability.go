package native

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	SecretGenerateTool = "secret_generate"
	SecretListTool     = "secret_list"
	SecretRevokeTool   = "secret_revoke"
)

func generateSecret(ctx context.Context, service *secretcap.Service, args map[string]any, tctx tools.ToolContext) (string, error) {
	name, err := secretGenerateString(args, "name", false)
	if err != nil {
		return "", err
	}
	variable, err := secretGenerateString(args, "variable", true)
	if err != nil {
		return "", err
	}
	purpose, err := secretGenerateString(args, "purpose", true)
	if err != nil {
		return "", err
	}
	scope, err := secretGenerateString(args, "scope", true)
	if err != nil {
		return "", err
	}
	format, err := secretGenerateString(args, "format", true)
	if err != nil {
		return "", err
	}
	byteCount, err := secretGenerateInteger(args, "bytes", 16, 128, 32)
	if err != nil {
		return "", err
	}
	agentUseTTLSeconds, err := secretGenerateInteger(args, "agent_use_ttl_seconds", 60, 31536000, 0)
	if err != nil {
		return "", err
	}
	meta, err := service.Generate(ctx, secretcap.GenerateRequest{
		ProjectID: tctx.Identity.ProjectID, ChatSessionID: tctx.ChatSessionID(), SessionID: tctx.Identity.SessionID,
		OperationID: tctx.Identity.ToolCallID, Name: name, Variable: variable, Purpose: purpose, Scope: scope, Format: format,
		Bytes: byteCount, AgentUseTTL: time.Duration(agentUseTTLSeconds) * time.Second,
	})
	if err != nil {
		return "", secretCapabilityFailure(err)
	}
	usage := SecretUsageForTurn(tctx, meta.Variable)
	encoded, err := literaljson.Marshal(map[string]any{
		"secret": meta, "variable": meta.Variable, "created": true, "value_disclosed": false,
		"usage": usage,
	})
	return string(encoded), err
}

// SecretUsageChannels is the structured set of secret-bearing channels
// reachable in a turn, derived strictly from toolcontract surface classes
// and the turn's callable reach.
type SecretUsageChannels struct {
	Known         bool
	ProgramTools  []string
	TerminalOpen  bool
	TerminalSend  bool
	ArgumentTools []string
}

type secretTurnChannels struct {
	commandTools    []string
	hasTerminalOpen bool
	hasTerminalSend bool
	hasArgumentTool bool
}

func resolveSecretTurnChannels(reach toolreach.Request) secretTurnChannels {
	ch := secretChannelsForReach(reach)
	return secretTurnChannels{
		commandTools:    ch.ProgramTools,
		hasTerminalOpen: ch.TerminalOpen,
		hasTerminalSend: ch.TerminalSend,
		hasArgumentTool: len(ch.ArgumentTools) > 0,
	}
}

func secretChannelsForReach(reach toolreach.Request) SecretUsageChannels {
	if !reach.Known() {
		return SecretUsageChannels{}
	}
	channels := SecretUsageChannels{Known: true}
	offered := reach.OfferedNames()
	slices.Sort(offered)
	for _, name := range offered {
		if reach.Status(name) != toolreach.Callable {
			continue
		}
		c, ok := toolcontract.Lookup(name)
		if !ok {
			continue
		}
		switch c.SecretReferenceSurface {
		case toolcontract.SecretSurfaceCommand:
			channels.ProgramTools = append(channels.ProgramTools, name)
		case toolcontract.SecretSurfaceTerminal:
			switch name {
			case toolcontract.ToolTerminalOpen:
				channels.TerminalOpen = true
			case toolcontract.ToolTerminalSend:
				channels.TerminalSend = true
			}
		case toolcontract.SecretSurfaceFile, toolcontract.SecretSurfaceHTTPRequest, toolcontract.SecretSurfaceMCP:
			channels.ArgumentTools = append(channels.ArgumentTools, name)
		case toolcontract.SecretSurfaceNone:
		}
	}
	return channels
}

// SecretChannelsForTurn computes the structured secret-bearing channels
// reachable in tctx's turn reach.
func SecretChannelsForTurn(tctx tools.ToolContext) SecretUsageChannels {
	return secretChannelsForReach(tools.TurnReach(tctx))
}

// SecretUsageForTurn renders the secret usage hint strictly from the tools
// offered in tctx's turn reach, never naming unoffered tools or surfaces.
func SecretUsageForTurn(tctx tools.ToolContext, variable string) string {
	channels := SecretChannelsForTurn(tctx)
	if !channels.Known {
		if variable != "" {
			return fmt.Sprintf("Use \"$%s\" in a supported shell-program secret sink or pass the reference token in a supported tool field; the host resolves it only after policy and approval checks.", variable)
		}
		return "Use the reference token in a supported outbound tool field; the host resolves it only after policy and approval checks."
	}
	var parts []string
	if variable != "" && len(channels.ProgramTools) > 0 {
		parts = append(parts, fmt.Sprintf("In %s (no env field), expand \"$%s\" in a supported secret sink.", strings.Join(channels.ProgramTools, " and "), variable))
	}
	if channels.TerminalOpen {
		envKey := variable
		if envKey == "" {
			envKey = "ADMIN_PASSWORD"
		}
		parts = append(parts, fmt.Sprintf("In terminal_open, pass the reference token in env (e.g. env: {%q: \"<reference>\"}) with argv command, not \"$%s\".", envKey, envKey))
	} else if channels.TerminalSend {
		parts = append(parts, "In terminal_send, pass the reference token.")
	}
	if len(channels.ArgumentTools) > 0 {
		parts = append(parts, "In argument tools, pass the reference token.")
	} else if len(parts) == 0 {
		parts = append(parts, "Pass the reference token to a supported tool field.")
	}
	parts = append(parts, "The host resolves it only after policy and approval checks.")
	return strings.Join(parts, " ")
}

func secretCapabilityFailure(err error) error {
	var varInvalid *secretcap.VariableInvalidError
	if errors.As(err, &varInvalid) {
		data := map[string]any{"field": "variable", "reason": varInvalid.Reason}
		if varInvalid.Holder != "" {
			data["secret_variable_holder"] = varInvalid.Holder
		}
		return &toolrejection.ToolReject{Code: policycode.SecretVariableInvalid, Retryable: true, Data: data}
	}
	if errors.Is(err, secretcap.ErrInvalidReference) {
		return &toolrejection.ToolReject{Code: policycode.SecretReferenceInvalid, Retryable: true}
	}
	if reject, ok := toolrejection.SecretCapabilityReject(err); ok {
		return reject
	}
	code, retryable := policycode.SecretStoreUnavailable, false
	switch {
	case errors.Is(err, secretcap.ErrHumanAuthored):
		code = policycode.SecretRevokeHumanOwned
	case errors.Is(err, secretcap.ErrInvalidGenerate):
		code, retryable = policycode.SecretGenerateInvalid, true
	}
	reject := &toolrejection.ToolReject{Code: code, Retryable: retryable}
	var invalid *secretcap.ValidationError
	if code == policycode.SecretGenerateInvalid && errors.As(err, &invalid) {
		reject.Data = map[string]any{"field": invalid.Field, "reason": invalid.Reason}
	}
	return reject
}

func secretGenerateInteger(args map[string]any, field string, minimum, maximum, fallback int) (int, error) {
	raw, present := args[field]
	if !present {
		return fallback, nil
	}
	var value int
	switch n := raw.(type) {
	case int:
		value = n
	case int64:
		if n < int64(minimum) || n > int64(maximum) {
			return 0, invalidSecretGenerateInteger(field, minimum, maximum)
		}
		value = int(n)
	case float64:
		if n < float64(minimum) || n > float64(maximum) || float64(int(n)) != n {
			return 0, invalidSecretGenerateInteger(field, minimum, maximum)
		}
		value = int(n)
	default:
		return 0, invalidSecretGenerateInteger(field, minimum, maximum)
	}
	if value < minimum || value > maximum {
		return 0, invalidSecretGenerateInteger(field, minimum, maximum)
	}
	return value, nil
}

func invalidSecretGenerateInteger(field string, minimum, maximum int) error {
	return &toolrejection.ToolReject{Code: policycode.SecretGenerateInvalid, Retryable: true, Data: map[string]any{"field": field, "reason": "must be an integer within the declared bounds", "min": minimum, "max": maximum}}
}

func secretGenerateString(args map[string]any, field string, optional bool) (string, error) {
	raw, present := args[field]
	if !present && optional {
		return "", nil
	}
	value, ok := raw.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", &toolrejection.ToolReject{Code: policycode.SecretGenerateInvalid, Retryable: true, Data: map[string]any{"field": field, "reason": "must be a nonempty string when supplied"}}
	}
	return value, nil
}

func GenerateHandler(service *secretcap.Service) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		return generateSecret(ctx, service, args, tctx)
	}
}

func ListHandler(service *secretcap.Service) tools.ToolHandler {
	return func(ctx context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		items, err := service.List(ctx, tctx.Identity.ProjectID, tctx.ChatSessionID())
		if err != nil {
			return "", secretCapabilityFailure(err)
		}
		tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactFound, Count: len(items), Noun: "secrets"})
		encoded, err := literaljson.Marshal(map[string]any{"items": items, "count": len(items), "values_disclosed": false})
		return string(encoded), err
	}
}

func RevokeHandler(service *secretcap.Service) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		reference, hasRef := args["reference"].(string)
		variable, hasVar := args["variable"].(string)
		reference = strings.TrimSpace(reference)
		variable = strings.TrimSpace(variable)
		hasRef = hasRef && reference != ""
		hasVar = hasVar && variable != ""
		if hasRef == hasVar {
			return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
				"tool":   SecretRevokeTool,
				"reason": "pass exactly one of reference or variable",
			})
		}
		var (
			meta secretcap.Metadata
			err  error
		)
		if hasVar {
			meta, err = service.RevokeByVariable(ctx, tctx.Identity.ProjectID, tctx.ChatSessionID(), variable)
			if errors.Is(err, secretcap.ErrVariableUnset) {
				names, omitted, _ := service.LiveVariableNames(ctx, tctx.Identity.ProjectID, tctx.ChatSessionID())
				data := map[string]any{
					"unset_variable":   variable,
					"secret_variables": names,
				}
				if omitted > 0 {
					data["secret_variables_omitted"] = omitted
				}
				return "", &toolrejection.ToolReject{Code: policycode.SecretVariableUnset, Retryable: true, Data: data}
			}
		} else {
			meta, err = service.RevokeByAgent(ctx, tctx.Identity.ProjectID, tctx.ChatSessionID(), reference)
		}
		if err != nil {
			return "", secretCapabilityFailure(err)
		}
		encoded, err := literaljson.Marshal(map[string]any{
			"secret": meta, "variable": meta.Variable, "reference": meta.Reference, "revoked": true, "value_disclosed": false,
		})
		return string(encoded), err
	}
}

func RegisterSecretCapabilityTools(reg *tools.DefaultRegistry, service *secretcap.Service) error {
	if reg == nil || service == nil {
		return fmt.Errorf("registry and secret capability service required")
	}
	if err := reg.Register(SecretGenerateTool, GenerateHandler(service)); err != nil {
		return err
	}
	if err := reg.Register(SecretListTool, ListHandler(service)); err != nil {
		return err
	}
	return reg.Register(SecretRevokeTool, RevokeHandler(service))
}
