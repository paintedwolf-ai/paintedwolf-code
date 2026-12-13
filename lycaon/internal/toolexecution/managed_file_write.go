package toolexecution

import (
	"context"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// checkManagedWriteLegacyDenials honors explicit legacy tool denials (such as
// deny: [write], deny: [edit], or deny: [jq_edit]) so portable command access
// cannot turn a denied secret mutation into an allowed one.
func (e *Executor) checkManagedWriteLegacyDenials(
	ctx context.Context,
	profileID string,
	bound toolcontract.BoundOperation,
	req *tools.FileSecretWriteRequest,
) error {
	if req == nil || len(req.LegacyDeniedTools) == 0 {
		return nil
	}
	inv := bound.Invocation()
	failClosed := func(toolName, reason string) error {
		return &toolrejection.ToolReject{
			Code:         "COMMAND_OPERATION_NOT_ALLOWED",
			FailureClass: api.FailureClassPolicyRejection,
			OwnerRef:     bound.Definition().ReadOnlyFacts().Contract.Owner,
			Data: map[string]any{
				"tool":              toolName,
				"command":           req.Command,
				"native_command":    req.Command,
				"profile":           profileID,
				"reason":            reason,
				"source_start_byte": inv.Span.StartByte,
				"source_end_byte":   inv.Span.EndByte,
				"source_line":       inv.Span.Line,
				"source_column":     inv.Span.Column,
				"source_unit_id":    inv.SourceUnitID,
			},
		}
	}
	if e == nil || e.Metadata == nil || e.Metadata.policy == nil {
		return failClosed(req.LegacyDeniedTools[0], "explicit_tool_denial_unavailable")
	}
	checker, ok := e.Metadata.policy.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return failClosed(req.LegacyDeniedTools[0], "explicit_tool_denial_unavailable")
	}
	for _, legacyTool := range req.LegacyDeniedTools {
		denied, err := checker.ExplicitToolDenied(ctx, profileID, legacyTool)
		if err != nil {
			return err
		}
		if denied {
			return failClosed(legacyTool, "explicit_tool_denied")
		}
	}
	return nil
}

// managedFileWriteResolver returns the single host resolution and file-screen
// callback attached to admitted managed-write invocations (sed / yq).
func (e *Executor) managedFileWriteResolver() tools.FileSecretWriteResolver {
	return func(ctx context.Context, tc tools.ToolContext, req tools.FileSecretWriteRequest) (*secretcap.Resolution, error) {
		if e == nil || e.Secrets == nil || e.Secrets.secretResolver == nil {
			return nil, &toolrejection.ToolReject{Code: "SECRET_REFERENCE_UNAVAILABLE"}
		}
		operands := make(map[string]any, len(req.ReferenceIDs))
		for i, id := range req.ReferenceIDs {
			operands["ref_"+strconv.Itoa(i)] = secretmatch.ReferenceToken(id)
		}
		resolution, err := e.Secrets.secretResolver(ctx, operands, secretcap.ResolveContext{
			ProjectID:     strings.TrimSpace(tc.Identity.ProjectID),
			ChatSessionID: tc.ChatSessionID(),
			SessionID:     strings.TrimSpace(tc.Identity.SessionID),
			ToolName:      strings.TrimSpace(req.Command),
			ToolCallID:    tc.Identity.ToolCallID,
		})
		if err != nil {
			return nil, secretReferenceReject(err)
		}
		if req.LineOriented && resolution.HasUnsafeFileBytes() {
			resolution.Withhold(ctx)
			resolution.Finish(ctx)
			return nil, &toolrejection.ToolReject{
				Code: "SECRET_REFERENCE_VALUE_UNSAFE",
				Data: map[string]any{"tool": req.Command},
			}
		}
		screenTC := tc
		screenTC.Effects.Secrets = resolution
		screenTC.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceFile
		screenArgs := map[string]any{"path": req.TargetDisplayPath}
		screenTC.Effects.CanonicalArgs = screenArgs
		screenCtx := secretcap.WithResolution(ctx, resolution)
		if err := e.Secrets.screenFileSecrets(screenCtx, req.Command, screenArgs, screenTC); err != nil {
			resolution.Withhold(ctx)
			resolution.Finish(ctx)
			return nil, err
		}
		if err := resolution.Precheck(screenCtx, nil); err != nil {
			resolution.Withhold(ctx)
			resolution.Finish(ctx)
			return nil, toolrejection.HeldHandOffReject(string(secretmatch.SurfaceFile), err)
		}
		return resolution, nil
	}
}
