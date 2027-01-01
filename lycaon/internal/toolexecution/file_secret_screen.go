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

	finding := argvSecretFinding(secretmatch.SurfaceFile, tool, tc, known[0], known)
	finding.DestinationID, finding.DestinationLabel = fileSecretDestination(fileSecretPath(args))
	finding.CommandLine = e.secretMatcher.RedactString(ctx, tc.Invocation.SubmittedCommand)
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

// checkSecretWriteDenials honors explicit legacy tool denials (such as
// deny: [write], deny: [edit], or deny: [jq_edit]) so portable command access
// cannot turn a denied secret mutation into an allowed one.
func checkSecretWriteDenials(
	ctx context.Context,
	meta *Metadata,
	profileID string,
	bound toolcontract.BoundOperation,
	writeTools []string,
) error {
	if len(writeTools) == 0 {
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
				"command":           bound.Command(),
				"native_command":    bound.Command(),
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
	if meta == nil || meta.policy == nil {
		return failClosed(writeTools[0], "explicit_tool_denial_unavailable")
	}
	checker, ok := meta.policy.(interface {
		ExplicitToolDenied(context.Context, string, string) (bool, error)
	})
	if !ok {
		return failClosed(writeTools[0], "explicit_tool_denial_unavailable")
	}
	for _, legacyTool := range writeTools {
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
func managedFileWriteResolver(secrets *Secrets) tools.FileSecretWriteResolver {
	return func(ctx context.Context, tc tools.ToolContext, req tools.FileSecretWriteRequest) (*secretcap.Resolution, error) {
		if secrets == nil || secrets.secretResolver == nil {
			return nil, &toolrejection.ToolReject{Code: policycode.SecretReferenceUnavailable}
		}
		operands := make(map[string]any, len(req.ReferenceIDs))
		for i, id := range req.ReferenceIDs {
			operands["ref_"+strconv.Itoa(i)] = secretmatch.ReferenceToken(id)
		}
		place, screened := secretcap.TextFragment, req.LineOriented
		if req.Text != nil {
			operands["text"], place, screened = req.Text.Text, req.Text.Place, true
		}
		resolution, err := secrets.secretResolver(ctx, operands, secretcap.ResolveContext{
			ProjectID:     strings.TrimSpace(tc.Identity.ProjectID),
			ChatSessionID: tc.ChatSessionID(),
			SessionID:     strings.TrimSpace(tc.Identity.SessionID),
			ToolName:      strings.TrimSpace(req.Command),
			ToolCallID:    tc.Identity.ToolCallID,
			Derived:       tc.Effects.DerivedTexts,
		})
		if err != nil {
			return nil, secretReferenceReject(err)
		}
		if screened {
			if misplaced := resolution.Misplaced(operands, place); misplaced != nil {
				resolution.Withhold(ctx)
				resolution.Finish(ctx)
				return nil, misplacedSecretReject(req.Command, misplaced)
			}
		}
		screenTC := tc
		screenTC.Effects.Secrets = resolution
		screenTC.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceFile
		screenArgs := map[string]any{"path": req.TargetAbsPath}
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

// shownSecretLine bounds the line a refusal repeats.
const shownSecretLine = 200

// misplacedSecretReject states which line of the text a value would break.
func misplacedSecretReject(tool string, misplaced *secretcap.Misplacement) *toolrejection.ToolReject {
	data := map[string]any{"tool": tool}
	switch {
	case misplaced.Null:
		data["secret_value_null"] = true
	case misplaced.OpenLine:
		data["secret_after_open_line"] = true
	default:
		if _, alone := secretmatch.ParseReferenceToken(misplaced.Text); alone {
			// The edit puts its text inside a line that it does not show here,
			// so the refusal names no line.
			break
		}
		data["secret_line"] = misplaced.Line
		if len(misplaced.Text) <= shownSecretLine {
			data["secret_line_text"] = misplaced.Text
		}
	}
	return &toolrejection.ToolReject{Code: policycode.SecretReferenceValueUnsafe, Data: data}
}
