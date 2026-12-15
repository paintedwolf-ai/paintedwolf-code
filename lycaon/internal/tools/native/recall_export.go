package native

import (
	"context"
	"encoding/json"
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
	rawFallback string,
	explicitLimit int,
) (string, error) {
	if result == nil {
		return rawFallback, nil
	}

	// Record views (other than dedicated scan.findings JSONL already handled
	// inside scan/toolapi), history pages, and explicit evidence windows use the
	// shared single-response JSON publisher. Transformed JSON envelopes are never
	// marked as exact source mappings, and mixed/external custody is preserved.
	if result.Record != nil {
		origin := originForRecallRecordView(result.Record)
		return tools.PublishSingleJSONResponse(ctx, tctx, rawDest, rawFallback, origin, map[string]any{
			"view":       result.Record.View,
			"resolution": result.Resolution,
		})
	}
	if result.History != nil || result.Window != nil {
		origin := originForRecallHistoryOrWindow(result)
		meta := map[string]any{
			"resolution":   result.Resolution,
			"scope_stated": result.ScopeStated,
		}
		if result.NextRequest != nil {
			meta["next_request"] = result.NextRequest
		}
		return tools.PublishSingleJSONResponse(ctx, tctx, rawDest, rawFallback, origin, meta)
	}

	// Unwindowed evidence query: dedicated selector emitting authorized hits in
	// query order with complete retained bodies, bounded partial JSON envelope
	// with advancing continuation, and origin bound ONLY to included records
	// after framing.
	rows := make([]json.RawMessage, 0, len(result.Hits))
	for _, hit := range result.Hits {
		encoded, err := literaljson.Marshal(hit)
		if err != nil {
			return "", err
		}
		rows = append(rows, json.RawMessage(encoded))
	}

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

	// Base origin is overridden by framed.Origin computed strictly from the
	// included prefix of result.Hits after framing.
	receipt, err := tools.PublishSaveAs(ctx, tctx, rawDest, 0, scratchexport.OriginInput{
		Custody:           scratchexport.CustodyLocal,
		SourceTool:        recall.ToolName,
		ExactMappingValid: false,
	}, func(ceiling int64) (scratchexport.FramedPayload, error) {
		minRows := 0
		if len(rows) > 0 {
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
		includedCount := len(result.Hits)
		if framed.Rows != nil && int(*framed.Rows) < includedCount {
			includedCount = int(*framed.Rows)
		}
		includedOrigin := originForRecallHits(result.Hits[:includedCount])
		framed.Origin = &includedOrigin
		return framed, nil
	})
	if err != nil {
		return scratchexport.AttachExportFailure(rawFallback, rawDest, err), nil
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
