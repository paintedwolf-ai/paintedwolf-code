package native

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func exportRecallResult(
	ctx context.Context,
	tctx tools.ToolContext,
	rawDest string,
	result *recall.Result,
	explicitLimit int,
) (string, error) {
	if result == nil {
		return "", nil
	}

	// Record views (other than dedicated scan.findings JSONL already handled
	// inside scan/toolapi), history pages, and explicit evidence windows use the
	// shared single-response JSON publisher. Transformed JSON envelopes are never
	// marked as exact source mappings, and mixed/external custody is preserved.
	if result.Record != nil {
		raw, err := literaljson.Marshal(result)
		if err != nil {
			return "", err
		}
		origin := originForRecallRecordView(result.Record)
		return tools.PublishSingleJSONResponse(ctx, tctx, rawDest, string(raw), origin, map[string]any{
			"view":       result.Record.View,
			"resolution": result.Resolution,
		})
	}
	if result.History != nil || result.Window != nil {
		raw, err := literaljson.Marshal(result)
		if err != nil {
			return "", err
		}
		origin := originForRecallHistoryOrWindow(result)
		meta := map[string]any{
			"resolution":   result.Resolution,
			"scope_stated": result.ScopeStated,
		}
		if result.NextRequest != nil {
			meta["next_request"] = result.NextRequest
		}
		return tools.PublishSingleJSONResponse(ctx, tctx, rawDest, string(raw), origin, meta)
	}

	// Unwindowed evidence query: dedicated selector emitting authorized hits in
	// query order with complete retained bodies, bounded incremental encoding
	// against the effective byte ceiling, advancing continuation, and origin
	// bound ONLY to included records after framing.
	var originalTotal *int64
	if result.Count.Relation == recall.RelationExact {
		v := int64(result.Count.Value)
		originalTotal = &v
	}

	builder := func(included []json.RawMessage, exportTruncated bool, nextOffset int) (json.RawMessage, any, error) {
		env := map[string]any{
			"resolution":   result.Resolution,
			"scope_stated": result.ScopeStated,
			"query_stated": result.QueryStated,
			"count":        result.Count,
			"hits":         included,
			"truncated":    result.Truncated || exportTruncated,
			"receipt":      result.Receipt,
		}
		if result.Removed > 0 {
			env["removed"] = result.Removed
		}
		if len(result.Issues) > 0 {
			env["issues"] = result.Issues
		}
		var cont any
		if exportTruncated {
			cont = scratchexport.PartialContinuation{NextOffset: nextOffset}
			env["continuation"] = cont
		}
		raw, err := literaljson.Marshal(env)
		return json.RawMessage(raw), cont, err
	}

	meta := map[string]any{
		"resolution":   result.Resolution,
		"scope_stated": result.ScopeStated,
		"count":        result.Count,
		"receipt":      result.Receipt,
	}
	if result.Removed > 0 {
		meta["removed"] = result.Removed
	}
	var formatted string
	formatFn := func(receipt scratchexport.Receipt) (string, error) {
		out, err := scratchexport.FormatSavedEnvelope(receipt, meta)
		if err == nil {
			formatted = out
		}
		return out, err
	}
	var boundedFallback string
	var fallbackRecorded bool
	fallbackFn := func(exportErr error) string {
		if boundedFallback == "" {
			bounded := recall.BoundResultForInline(result, explicitLimit)
			if bounded != nil && !fallbackRecorded {
				fallbackRecorded = true
				for _, hit := range bounded.Hits {
					tctx.RecordSourceContext(hit.SourceContext)
				}
			}
			if boundedRaw, encErr := literaljson.Marshal(bounded); encErr == nil {
				boundedFallback = string(boundedRaw)
			}
		}
		return scratchexport.AttachExportFailure(boundedFallback, rawDest, exportErr)
	}

	// Base origin is overridden by framed.Origin computed strictly from the
	// included prefix of result.Hits after framing.
	receipt, err := tools.PublishSaveAsWithResponse(ctx, tctx, rawDest, 0, scratchexport.OriginInput{
		Custody:           scratchexport.CustodyLocal,
		SourceTool:        recall.ToolName,
		ExactMappingValid: false,
	}, func(ceiling int64) (scratchexport.FramedPayload, error) {
		// Incrementally encode only as many rows as can possibly fit under
		// ceiling so we never materialize/copy 1000 complete bodies when a
		// smaller ceiling applies.
		rows := make([]json.RawMessage, 0, min(len(result.Hits), 32))
		var encodedBytes int64
		stoppedEarly := false
		for i, hit := range result.Hits {
			encoded, encErr := literaljson.Marshal(hit)
			if encErr != nil {
				return scratchexport.FramedPayload{}, encErr
			}
			rowSize := int64(len(encoded)) + 1
			if i > 0 && ceiling > 0 && encodedBytes+rowSize > ceiling {
				stoppedEarly = true
				break
			}
			rows = append(rows, json.RawMessage(encoded))
			encodedBytes += rowSize
		}

		minRows := 0
		if len(result.Hits) > 0 {
			minRows = 1
		}
		framed, frameErr := scratchexport.FrameJSONRowsEnvelope(rows, ceiling, scratchexport.RowsEnvelopeOptions{
			StartOffset:       0,
			ExplicitLimit:     explicitLimit,
			MinRows:           minRows,
			ProducerTruncated: result.Truncated,
			OriginalTotal:     originalTotal,
		}, builder)
		if frameErr != nil {
			return scratchexport.FramedPayload{}, frameErr
		}
		// If our incremental byte guard stopped encoding before the end of
		// result.Hits and FrameJSONRowsEnvelope kept all of rows, re-build the
		// partial envelope with exportTruncated=true and advancing continuation!
		includedCount := len(rows)
		if framed.Rows != nil && int(*framed.Rows) < includedCount {
			includedCount = int(*framed.Rows)
		}
		if stoppedEarly && !framed.ExportTruncated && includedCount < len(result.Hits) {
			rawPartial, cont, buildErr := builder(rows[:includedCount], true, includedCount)
			if buildErr != nil {
				return scratchexport.FramedPayload{}, buildErr
			}
			if int64(len(rawPartial)) > ceiling && includedCount > minRows {
				includedCount--
				rawPartial, cont, buildErr = builder(rows[:includedCount], true, includedCount)
				if buildErr != nil {
					return scratchexport.FramedPayload{}, buildErr
				}
			}
			if int64(len(rawPartial)) > ceiling {
				return scratchexport.FramedPayload{}, scratchexport.ErrRecordTooLarge
			}
			nRows := int64(includedCount)
			framed.Bytes = rawPartial
			framed.Complete = false
			framed.ExportTruncated = true
			framed.Rows = &nRows
			framed.Continuation = cont
		}
		includedOrigin := originForRecallHits(result.Hits[:includedCount])
		framed.Origin = &includedOrigin
		return framed, nil
	}, formatFn, fallbackFn)
	if err != nil {
		if errors.Is(err, scratchexport.ErrOutcomePersistence) && receipt.SavedPath != "" {
			if formatted != "" {
				return formatted, nil
			}
			return scratchexport.FormatSavedEnvelope(receipt, meta)
		}
		return fallbackFn(err), nil
	}
	if formatted != "" {
		return formatted, nil
	}
	return scratchexport.FormatSavedEnvelope(receipt, meta)
}

func originForRecallHits(hits []recall.Hit) scratchexport.OriginInput {
	ranges := make([]scratchexport.RangeProvenance, 0, len(hits))
	hasLocal := false
	hasExternal := false
	var urls []string

	for i, hit := range hits {
		idx := i
		isExt := hit.Untrusted || strings.TrimSpace(hit.URL) != ""
		custody := scratchexport.CustodyLocal
		if isExt {
			custody = scratchexport.CustodyExternal
			hasExternal = true
			if u := strings.TrimSpace(hit.URL); u != "" {
				urls = append(urls, u)
			}
		} else {
			hasLocal = true
		}
		// Transformed JSON envelope never marks exact source mapping by default.
		ranges = append(ranges, scratchexport.RangeProvenance{
			RecordIndex:  &idx,
			SourceHandle: hit.Handle,
			SourceTool:   hit.Tool,
			SourcePath:   hit.Path,
			SourceURL:    hit.URL,
			Custody:      custody,
			ExactMapping: false,
		})
	}

	custody := scratchexport.CustodyLocal
	switch {
	case hasExternal && hasLocal:
		custody = scratchexport.CustodyMixed
	case hasExternal:
		custody = scratchexport.CustodyExternal
	}
	return scratchexport.NormalizeOrigin(scratchexport.OriginInput{
		Custody:           custody,
		ExternalUntrusted: hasExternal,
		SourceTool:        recall.ToolName,
		SourceURLs:        urls,
		ExactMappingValid: false,
		Ranges:            ranges,
	})
}

func originForRecallHistoryOrWindow(result *recall.Result) scratchexport.OriginInput {
	origin := originForRecallHits(result.Hits)
	// History pages and evidence windows can carry external/untrusted content
	// even when Hits is empty (e.g. direct window/history payload). Preserve
	// conservative mixed custody whenever untrusted markers appear.
	if result.History != nil {
		// Session transcript history may include mixed local + external tool outputs.
		origin.Custody = scratchexport.CustodyMixed
		origin.ExternalUntrusted = true
	}
	if result.Window != nil && (origin.Custody == scratchexport.CustodyLocal && len(result.Hits) == 0) {
		origin.Custody = scratchexport.CustodyMixed
		origin.ExternalUntrusted = true
	}
	origin.ExactMappingValid = false
	return scratchexport.NormalizeOrigin(origin)
}

func originForRecallRecordView(rec *recall.RecordResult) scratchexport.OriginInput {
	custody := scratchexport.CustodyLocal
	external := false
	if rec != nil {
		if spec, ok := scratchexport.RecordViewSpec(rec.View); ok {
			custody = spec.DefaultCustody
		}
		// Views that may aggregate external/untrusted observations carry
		// conservative mixed custody unless proven purely local.
		switch rec.View {
		case "worker.history", "held.call", "shared.findings", "workflow.review":
			custody = scratchexport.CustodyMixed
			external = true
		}
	}
	return scratchexport.NormalizeOrigin(scratchexport.OriginInput{
		Custody:           custody,
		ExternalUntrusted: external,
		SourceTool:        recall.ToolName,
		ExactMappingValid: false,
	})
}
