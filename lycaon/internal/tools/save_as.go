package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// TrustedSaveAsInvocationID derives a non-reusable host occurrence ID for
// save_as intents and replay. It uses the established host-minted
// tc.Invocation.ID where available, or a trusted (MessageID, ToolCallID) pair;
// it NEVER falls back to SessionID or a bare model-supplied ToolCallID alone.
func TrustedSaveAsInvocationID(tc ToolContext) (string, error) {
	if inv := strings.TrimSpace(tc.Invocation.ID); inv != "" {
		return inv, nil
	}
	msgID := strings.TrimSpace(tc.Identity.MessageID)
	callID := strings.TrimSpace(tc.Identity.ToolCallID)
	if msgID != "" && callID != "" {
		return msgID + ":" + callID, nil
	}
	return "", fmt.Errorf("%w: trusted invocation identity (invocation.id or message_id+tool_call_id) is required", scratchexport.ErrInvalidDestination)
}

// PreflightSaveAs validates scratch availability, offered-schema currency
// (rejecting stale offers), read-only/Ask posture, explicit scratch write
// authority, trusted invocation identity, same-occurrence durable replay, and
// the live rooted destination BEFORE invoking any consuming/effectful tool.
// If the exact (session, invocation) occurrence already settled, it returns
// the recorded ExportOutcome (preserving full bounded response, continuation,
// metadata, warnings, and post-consumption export failures) without repeating
// the producer or recreating a deleted working copy.
func PreflightSaveAs(ctx context.Context, tc ToolContext, toolName, rawDest string) (scratchexport.DestinationEffect, *scratchexport.ExportOutcome, error) {
	if tc.Host.ScratchExport == nil || strings.TrimSpace(tc.Host.SessionScratchDir) == "" {
		return scratchexport.DestinationEffect{}, nil, &toolrejection.ToolReject{
			Code:         SessionScratchUnavailableCode,
			BeforeEffect: true,
			Data:         map[string]any{"path": scratchexport.SafeScratchDestDisplay(rawDest)},
		}
	}
	if tc.Source.AskMode || tc.Source.ReadOnly {
		return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, fmt.Errorf("%w: read-only or Ask posture forbids save_as", scratchexport.ErrWriteNotAuthorized))
	}
	// Reject stale or unoffered save_as when the turn's offered schema is frozen.
	if toolName != "" && len(tc.Turn.TurnOfferedToolSchemas) > 0 {
		if !offeredSchemaAllowsSaveAs(tc.Turn.TurnOfferedToolSchemas[toolName]) {
			return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, fmt.Errorf("%w: save_as is not offered on %s under current turn surface", scratchexport.ErrWriteNotAuthorized, toolName))
		}
	}
	invID, err := TrustedSaveAsInvocationID(tc)
	if err != nil {
		return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
	}
	dest, replayedOutcome, replayed, replayErr := tc.Host.ScratchExport.LookupReplay(
		ctx,
		tc.Identity.SessionID,
		invID,
		tc.Host.SessionScratchDir,
		tc.Host.SessionScratchExportMetaDir,
		rawDest,
		tc.Host.AuthorizeScratchWrite,
	)
	if replayErr != nil {
		return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, replayErr)
	}
	if replayed {
		effect, effErr := scratchexport.BuildDestinationEffect(toolName, dest.RelPath)
		if effErr != nil {
			return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, effErr)
		}
		if tc.Effects.Out != nil {
			tc.Effects.Out.mu.Lock()
			copied := effect
			tc.Effects.Out.SaveAsEffect = &copied
			tc.Effects.Out.mu.Unlock()
		}
		out := replayedOutcome
		return effect, &out, nil
	}
	dest, err = tc.Host.ScratchExport.Preflight(
		ctx,
		tc.Host.SessionScratchDir,
		tc.Host.SessionScratchExportMetaDir,
		rawDest,
		tc.Host.AuthorizeScratchWrite,
	)
	if err != nil {
		return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
	}
	effect, err := scratchexport.BuildDestinationEffect(toolName, dest.RelPath)
	if err != nil {
		return scratchexport.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
	}
	if tc.Effects.Out != nil {
		tc.Effects.Out.mu.Lock()
		copied := effect
		tc.Effects.Out.SaveAsEffect = &copied
		tc.Effects.Out.mu.Unlock()
	}
	return effect, nil, nil
}

// FormatReplayedSaveAs renders a replayed ExportOutcome, preserving the exact
// recorded bounded operation response (including continuation, metadata,
// warnings, and post-consumption export failure fallbacks) so a prior export
// failure on a successful operation never turns into a fresh tool rejection.
func FormatReplayedSaveAs(outcome *scratchexport.ExportOutcome) (string, error) {
	if outcome == nil {
		return "", nil
	}
	if strings.TrimSpace(outcome.ResponseBody) != "" {
		return outcome.ResponseBody, nil
	}
	if outcome.Succeeded && outcome.Receipt != nil {
		return scratchexport.FormatSavedEnvelope(*outcome.Receipt, nil)
	}
	return "", MapSaveAsReject(outcome.Destination, fmt.Errorf("%w: %s (%s)", scratchexport.ErrRecordedExportFailed, outcome.ErrorCode, outcome.ErrorDetail))
}

// RecordSaveAsOutcome persists the final bounded operation response alongside
// the occurrence so replay preserves continuation, metadata, warnings, and
// post-consumption export failure fallbacks.
func RecordSaveAsOutcome(ctx context.Context, tc ToolContext, outcome scratchexport.ExportOutcome) {
	if tc.Host.ScratchExport == nil {
		return
	}
	invID, err := TrustedSaveAsInvocationID(tc)
	if err != nil {
		return
	}
	_ = tc.Host.ScratchExport.RecordFinalResponse(ctx, tc.Identity.SessionID, invID, outcome)
}

func offeredSchemaAllowsSaveAs(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return false
	}
	_, allowed := props[scratchexport.SaveAsArgName]
	return allowed
}

// PublishSaveAs stages, frames, binds custody, and atomically publishes a
// save_as export using the invocation's authoritative scratch export service
// and trusted invocation identity.
func PublishSaveAs(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	producerLimit int64,
	origin scratchexport.OriginInput,
	frame func(effectiveCeiling int64) (scratchexport.FramedPayload, error),
) (scratchexport.Receipt, error) {
	return PublishSaveAsWithResponse(ctx, tc, rawDest, producerLimit, origin, frame, nil, nil)
}

// PublishSaveAsWithResponse stages, frames, binds custody, and atomically
// publishes a save_as export while persisting the full bounded ResponseBody
// (or bounded post-consumption fallback) in ONE atomic outcome write,
// eliminating any two-write gap between bare receipt and response fidelity.
func PublishSaveAsWithResponse(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	producerLimit int64,
	origin scratchexport.OriginInput,
	frame func(effectiveCeiling int64) (scratchexport.FramedPayload, error),
	formatResponse func(receipt scratchexport.Receipt) (string, error),
	fallbackResponse func(exportErr error) string,
) (scratchexport.Receipt, error) {
	if tc.Host.ScratchExport == nil || strings.TrimSpace(tc.Host.SessionScratchDir) == "" {
		return scratchexport.Receipt{}, scratchexport.ErrScratchUnavailable
	}
	if tc.Source.AskMode || tc.Source.ReadOnly {
		return scratchexport.Receipt{}, scratchexport.ErrWriteNotAuthorized
	}
	invID, err := TrustedSaveAsInvocationID(tc)
	if err != nil {
		return scratchexport.Receipt{}, err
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
		FormatResponse:         formatResponse,
		FallbackResponse:       fallbackResponse,
	})
}

// PublishSingleJSONResponse implements the shared single-response publisher
// path: hands the immutable screened JSON bytes from one producer invocation
// directly to scratch publication before inline shortening. Transformed JSON
// envelopes are never marked as exact source mappings by default. Both
// success envelopes and post-consumption export failure fallbacks are
// persisted atomically in ONE outcome write (zero two-write gap), and a
// persistence failure never discards the original operation outcome.
func PublishSingleJSONResponse(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	rawJSON string,
	origin scratchexport.OriginInput,
	metadata map[string]any,
) (string, error) {
	// Never label a host-serialized JSON envelope as exact source by default.
	origin.ExactMappingValid = false
	for i := range origin.Ranges {
		origin.Ranges[i].ExactMapping = false
	}
	var formatted string
	formatFn := func(receipt scratchexport.Receipt) (string, error) {
		out, err := scratchexport.FormatSavedEnvelope(receipt, metadata)
		if err == nil {
			formatted = out
		}
		return out, err
	}
	fallbackFn := func(exportErr error) string {
		return scratchexport.AttachExportFailure(rawJSON, rawDest, exportErr)
	}
	receipt, err := PublishSaveAsWithResponse(ctx, tc, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		return scratchexport.FrameJSONEnvelope(json.RawMessage(rawJSON), ceiling, false, nil, nil, nil)
	}, formatFn, fallbackFn)
	if err != nil {
		// If publication succeeded on disk and only durable outcome recording
		// failed (durable intentPublished remains on disk for recovery), still
		// return the formatted saved envelope without losing the operation!
		if errors.Is(err, scratchexport.ErrOutcomePersistence) && receipt.SavedPath != "" {
			if formatted != "" {
				return formatted, nil
			}
			return scratchexport.FormatSavedEnvelope(receipt, metadata)
		}
		return fallbackFn(err), nil
	}
	if formatted != "" {
		return formatted, nil
	}
	return scratchexport.FormatSavedEnvelope(receipt, metadata)
}

// MapSaveAsReject translates a scratchexport error into a structured,
// provider-safe pre-execution ToolReject without exposing raw host paths or
// raw err.Error() strings.
func MapSaveAsReject(rawDest string, err error) error {
	if err == nil {
		return nil
	}
	var rej *toolrejection.ToolReject
	if errors.As(err, &rej) {
		return err
	}
	return &toolrejection.ToolReject{
		Code:         scratchexport.ErrorCode(err),
		BeforeEffect: true,
		Retryable:    errors.Is(err, scratchexport.ErrInvalidDestination) || errors.Is(err, scratchexport.ErrParentMissing) || errors.Is(err, scratchexport.ErrDestinationExists),
		Data: map[string]any{
			"path":   scratchexport.SafeScratchDestDisplay(rawDest),
			"detail": scratchexport.SafeRejectDetail(err),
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
