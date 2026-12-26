package toolexecution

import (
	"context"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// screenFileSecrets checks managed-secret references before a file tool commits bytes.
func (e *Secrets) screenFileSecrets(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) error {
	if e == nil {
		return nil
	}
	if !tc.Invocation.Contract.SecretReferenceSurface.IsFile() {
		return nil
	}
	if resolveRef, ok := args["resolve_secret_references"].(bool); ok && !resolveRef {
		return nil
	}
	if tc.Effects.Secrets == nil {
		return nil
	}
	known, err := tc.Effects.Secrets.Matches(e.secretMatcher, func(string) bool { return true })
	if err != nil {
		return argvSecretFaultReject(ctx, e, tool, tc, secretmatch.SurfaceFile, secretmatch.Match{}, secretmatch.NewAskFault(secretmatch.FaultStageScreenUnwired, err))
	}
	if len(known) == 0 {
		return nil
	}

	filePath := fileSecretPath(args)
	finding := argvSecretFinding(secretmatch.SurfaceFile, tool, tc, known[0], known)
	finding.DestinationID, finding.DestinationLabel = fileSecretDestination(filePath)
	finding.SecretNames = secretmatch.ManagedNames(known)
	finding.RecipientsLocal = true

	attribution := secretmatch.AskAttributionFrom(ctx)
	attribution.ProjectID = tc.Identity.ProjectID
	attribution.SessionID = tc.Identity.SessionID
	attribution.ToolCallID = tc.Identity.ToolCallID
	ctx = secretmatch.WithAskAttribution(ctx, attribution)

	return e.resolveArgumentSecretFinding(ctx, tool, tc, secretmatch.SurfaceFile, known[0], finding)
}

// fileSecretPath is the screened write's destination: a structured write names
// it, and a reached command form carries its single bound write target.
func fileSecretPath(args map[string]any) string {
	if path, ok := args["path"].(string); ok {
		return path
	}
	return toolcontract.SingleCommandWrite(args)
}

// fileSecretDestination is the recipient identity and label for a file write.
func fileSecretDestination(path string) (id, label string) {
	return "file:" + path, "Local file: " + path
}

// explicitToolDenied reports whether a profile names tool in its denies. known
// is false when the policy cannot tell.
func (e *Metadata) explicitToolDenied(ctx context.Context, profileID, tool string) (denied, known bool, err error) {
	if e == nil {
		return false, false, nil
	}
	checker, ok := e.policy.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return false, false, nil
	}
	denied, err = checker.ExplicitToolDenied(ctx, profileID, tool)
	return denied, true, err
}

// checkManagedWriteLegacyDenials refuses a managed secret write under a profile
// that denies write or a retired editing tool.
func checkManagedWriteLegacyDenials(
	ctx context.Context,
	meta *Metadata,
	profileID string,
	bound toolcontract.BoundOperation,
	req *tools.FileSecretWriteRequest,
) error {
	if req == nil {
		return nil
	}
	inv := bound.Invocation()
	failClosed := func(toolName, reason string) error {
		return &toolrejection.ToolReject{
			Code:         policycode.CommandOperationNotAllowed,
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
	for _, tool := range append([]string{"write"}, toolcontract.FormerTools("", true)...) {
		denied, known, err := meta.explicitToolDenied(ctx, profileID, tool)
		switch {
		case err != nil:
			return err
		case !known:
			return failClosed(tool, "explicit_tool_denial_unavailable")
		case denied:
			return failClosed(tool, "explicit_tool_denied")
		}
	}
	return nil
}

// managedFileWriteResolver returns the single host resolution and file-screen
// callback attached to admitted managed-write invocations (sed / yq).
func managedFileWriteResolver(secrets *Secrets) tools.FileSecretWriteResolver {
	return func(ctx context.Context, tc tools.ToolContext, req tools.FileSecretWriteRequest) (*secretcap.Resolution, error) {
		if secrets == nil || secrets.secretResolver == nil {
			return nil, &toolrejection.ToolReject{Code: policycode.SecretReferenceUnavailable}
		}
		operands := make(map[string]any, len(req.ReferenceIDs))
		for i, id := range req.ReferenceIDs {
			operands["ref_"+strconv.Itoa(i)] = secretmatch.ReferenceToken(id)
		}
		resolution, err := secrets.secretResolver(ctx, operands, secretcap.ResolveContext{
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
				Code: policycode.SecretReferenceValueUnsafe,
				Data: map[string]any{"tool": req.Command},
			}
		}
		screenTC := tc
		screenTC.Effects.Secrets = resolution
		screenTC.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceFile
		screenArgs := map[string]any{"path": req.TargetDisplayPath}
		screenTC.Effects.CanonicalArgs = screenArgs
		screenCtx := secretcap.WithResolution(ctx, resolution)
		if err := secrets.screenFileSecrets(screenCtx, req.Command, screenArgs, screenTC); err != nil {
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
