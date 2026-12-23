package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// SaveAsArg reads the optional save_as argument.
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
		return "", true, MapSaveAsReject(s, fmt.Errorf("%w: save_as is not a non-empty string", scratchexport.ErrInvalidDestination))
	}
	return s, true, nil
}

// TrustedSaveAsInvocationID identifies the call to its export records by the
// host-minted invocation, or by message and tool call together. A tool call ID
// alone is model-supplied and can repeat.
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

// PreflightSaveAs checks a save_as request before its tool runs. A call that
// already exported returns its recorded outcome, and its tool must not run again.
func PreflightSaveAs(ctx context.Context, tc ToolContext, toolName, rawDest string) (scratch.DestinationEffect, *scratchexport.ExportOutcome, error) {
	if tc.Host.ScratchExport == nil || strings.TrimSpace(tc.Host.SessionScratchDir) == "" {
		return scratch.DestinationEffect{}, nil, &toolrejection.ToolReject{
			Code:         policycode.SessionScratchUnavailable,
			BeforeEffect: true,
			Data:         map[string]any{"path": scratchexport.SafeScratchDestDisplay(rawDest)},
		}
	}
	if tc.Source.AskMode || tc.Source.ReadOnly {
		return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, fmt.Errorf("%w: read-only or Ask posture forbids save_as", scratchexport.ErrWriteNotAuthorized))
	}
	if toolName != "" && len(tc.Turn.TurnOfferedToolSchemas) > 0 {
		if !offeredSchemaAllowsSaveAs(tc.Turn.TurnOfferedToolSchemas[toolName]) {
			return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, fmt.Errorf("%w: save_as is not offered on %s under current turn surface", scratchexport.ErrWriteNotAuthorized, toolName))
		}
	}
	invID, err := TrustedSaveAsInvocationID(tc)
	if err != nil {
		return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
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
		return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, replayErr)
	}
	if replayed {
		effect, effErr := scratch.BuildDestinationEffect(toolName, dest.RelPath)
		if effErr != nil {
			return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, effErr)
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
		return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
	}
	effect, err := scratch.BuildDestinationEffect(toolName, dest.RelPath)
	if err != nil {
		return scratch.DestinationEffect{}, nil, MapSaveAsReject(rawDest, err)
	}
	if tc.Effects.Out != nil {
		tc.Effects.Out.mu.Lock()
		copied := effect
		tc.Effects.Out.SaveAsEffect = &copied
		tc.Effects.Out.mu.Unlock()
	}
	return effect, nil, nil
}

// FormatReplayedSaveAs renders the reply the recorded call gave.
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

// PublishSaveAsWithResponse saves a result and records the reply with it, so a
// repeated call gives the same reply.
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
		SurfaceID:              tc.Turn.TurnSurfaceID,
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

// RefuseSaveAs settles save_as for a completed operation whose result cannot be
// written as a file, and returns the reply that says so.
func RefuseSaveAs(ctx context.Context, tc ToolContext, rawDest, result string, cause error) string {
	reply := scratchexport.AttachExportFailure(result, rawDest, cause)
	invID, err := TrustedSaveAsInvocationID(tc)
	if tc.Host.ScratchExport == nil || err != nil {
		return reply
	}
	outcome, err := tc.Host.ScratchExport.Refuse(ctx, scratchexport.ServiceRequest{
		SessionID:        tc.Identity.SessionID,
		InvocationID:     invID,
		ScratchRoot:      tc.Host.SessionScratchDir,
		HostMetaRoot:     tc.Host.SessionScratchExportMetaDir,
		Destination:      rawDest,
		FallbackResponse: func(error) string { return reply },
	}, cause)
	if err != nil || outcome.ResponseBody == "" {
		return reply
	}
	return outcome.ResponseBody
}

// SingleJSONExportFacts is what the producer knows about its result beyond the
// bytes. PostFormat applies to every reply: saved, failed, and repeated.
type SingleJSONExportFacts struct {
	ProducerTruncated bool
	OriginalTotal     *int64
	Rows              *int64
	Continuation      any
	PostFormat        func(string) string
}

// PublishSingleJSONResponse saves one JSON result whole and returns the reply. The
// host serialized that JSON, so it is never an exact copy of a source.
func PublishSingleJSONResponse(
	ctx context.Context,
	tc ToolContext,
	rawDest string,
	rawJSON string,
	origin scratchexport.OriginInput,
	metadata map[string]any,
	facts SingleJSONExportFacts,
) (string, error) {
	origin.ExactMappingValid = false
	for i := range origin.Ranges {
		origin.Ranges[i].ExactMapping = false
	}
	applyPost := func(s string) string {
		if facts.PostFormat != nil {
			return facts.PostFormat(s)
		}
		return s
	}
	formatFn := func(receipt scratchexport.Receipt) (string, error) {
		out, err := scratchexport.FormatSavedEnvelope(receipt, metadata)
		if err != nil {
			return "", err
		}
		return applyPost(out), nil
	}
	fallbackFn := func(exportErr error) string {
		return applyPost(scratchexport.AttachExportFailure(rawJSON, rawDest, exportErr))
	}
	receipt, err := PublishSaveAsWithResponse(ctx, tc, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		return scratchexport.FrameJSONEnvelope(
			json.RawMessage(rawJSON),
			ceiling,
			facts.ProducerTruncated,
			facts.OriginalTotal,
			facts.Rows,
			facts.Continuation,
		)
	}, formatFn, fallbackFn)
	if err != nil {
		return fallbackFn(err), nil
	}
	return formatFn(receipt)
}

// MapSaveAsReject turns an export error into the refusal of a call that has not
// run. It carries no raw error text, which may name host paths.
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
			"path": scratchexport.SafeScratchDestDisplay(rawDest),
		},
	}
}
