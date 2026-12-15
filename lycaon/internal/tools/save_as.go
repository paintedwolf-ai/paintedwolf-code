package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// SaveAsArg extracts the optional save_as string argument. A missing property
// returns ("", false, nil) with zero behavioral effect.
func SaveAsArg(args map[string]any) (string, bool, error) {
	if args == nil {
		return "", false, nil
	}
	raw, present := args[scratchexport.SaveAsArgName]
	if !present || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", true, &toolrejection.ToolReject{
			Code: "TOOL_ARGS_INVALID",
			Data: map[string]any{
				"field":  scratchexport.SaveAsArgName,
				"reason": "save_as must be a non-empty relative path inside @scratch",
			},
		}
	}
	return s, true, nil
}

// PreflightSaveAs validates scratch availability, write-door authorization,
// and the live rooted destination BEFORE invoking any consuming/effectful tool.
func PreflightSaveAs(ctx context.Context, tc ToolContext, rawDest string) (scratchexport.Destination, error) {
	if tc.Host.ScratchExport == nil || strings.TrimSpace(tc.Host.SessionScratchDir) == "" {
		return scratchexport.Destination{}, &toolrejection.ToolReject{
			Code: SessionScratchUnavailableCode,
			Data: map[string]any{"path": rawDest},
		}
	}
	dest, err := tc.Host.ScratchExport.Preflight(
		ctx,
		tc.Host.SessionScratchDir,
		tc.Host.SessionScratchExportMetaDir,
		rawDest,
		tc.Host.AuthorizeScratchWrite,
	)
	if err != nil {
		return scratchexport.Destination{}, MapSaveAsReject(rawDest, err)
	}
	return dest, nil
}

// PublishSaveAs stages, frames, binds custody, and atomically publishes a
// save_as export using the invocation's authoritative scratch export service.
func PublishSaveAs(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	producerLimit int64,
	origin scratchexport.OriginInput,
	frame func(effectiveCeiling int64) (scratchexport.FramedPayload, error),
) (scratchexport.Receipt, error) {
	if tc.Host.ScratchExport == nil || strings.TrimSpace(tc.Host.SessionScratchDir) == "" {
		return scratchexport.Receipt{}, scratchexport.ErrScratchUnavailable
	}
	invID := strings.TrimSpace(tc.Identity.ToolCallID)
	if invID == "" {
		invID = "save-as:" + strings.TrimSpace(tc.Identity.SessionID)
	}
	return tc.Host.ScratchExport.Publish(ctx, scratchexport.ServiceRequest{
		SessionID:              tc.Identity.SessionID,
		InvocationID:           invID,
		ScratchRoot:            tc.Host.SessionScratchDir,
		HostMetaRoot:           tc.Host.SessionScratchExportMetaDir,
		Destination:            rawDest,
		ConfiguredSpillCeiling: int64(tc.Host.MaxToolSpillBytes),
		ProducerLimit:          producerLimit,
		Origin:                 origin,
		AuthorizeWrite:         tc.Host.AuthorizeScratchWrite,
		Frame:                  frame,
	})
}

// PublishSingleJSONResponse implements the shared single-response publisher
// path: hands the immutable screened JSON bytes from one producer invocation
// directly to scratch publication before inline shortening. On publication
// failure after the operation succeeded, returns the original outcome with
// export_error attached (never reporting the operation itself as failed).
func PublishSingleJSONResponse(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	rawJSON string,
	origin scratchexport.OriginInput,
	metadata map[string]any,
) (string, error) {
	receipt, err := PublishSaveAs(ctx, tc, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		return scratchexport.FrameJSONEnvelope(json.RawMessage(rawJSON), ceiling, false, nil, nil, nil)
	})
	if err != nil {
		return scratchexport.AttachExportFailure(rawJSON, rawDest, err), nil
	}
	return scratchexport.FormatSavedEnvelope(receipt, metadata)
}

// MapSaveAsReject translates a scratchexport error into a structured ToolReject.
func MapSaveAsReject(rawDest string, err error) error {
	if err == nil {
		return nil
	}
	var rej *toolrejection.ToolReject
	if errors.As(err, &rej) {
		return err
	}
	return &toolrejection.ToolReject{
		Code:      scratchexport.ErrorCode(err),
		Retryable: errors.Is(err, scratchexport.ErrInvalidDestination) || errors.Is(err, scratchexport.ErrParentMissing) || errors.Is(err, scratchexport.ErrDestinationExists),
		Data: map[string]any{
			"path":   rawDest,
			"detail": err.Error(),
		},
	}
}

type saveAsContextKey struct{}

type saveAsDispatch struct {
	dest    string
	handled bool
}

// WithSaveAsDispatch attaches a validated save_as destination to ctx so a
// domain service invoked via recall.record can run its dedicated selector
// before inline trimming and mark the export handled.
func WithSaveAsDispatch(ctx context.Context, dest string) (context.Context, func() bool) {
	d := &saveAsDispatch{dest: dest}
	return context.WithValue(ctx, saveAsContextKey{}, d), func() bool { return d.handled }
}

// SaveAsFromContext returns the active save_as destination if one was attached
// by recall for a dedicated service selector.
func SaveAsFromContext(ctx context.Context) (string, bool) {
	d, ok := ctx.Value(saveAsContextKey{}).(*saveAsDispatch)
	if !ok || d == nil || d.dest == "" {
		return "", false
	}
	return d.dest, true
}

// MarkSaveAsHandled records that a dedicated domain-service selector already
// published the save_as export so the caller does not re-export it.
func MarkSaveAsHandled(ctx context.Context) {
	if d, ok := ctx.Value(saveAsContextKey{}).(*saveAsDispatch); ok && d != nil {
		d.handled = true
	}
}
