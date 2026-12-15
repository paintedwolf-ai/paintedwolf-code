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
	// shared single-response JSON publisher.
	if result.Record != nil {
		custody := scratchexport.CustodyLocal
		if spec, ok := scratchexport.RecordViewSpec(result.Record.View); ok {
			custody = spec.DefaultCustody
		}
		return tools.PublishSingleJSONResponse(ctx, tctx, rawDest, rawFallback, scratchexport.OriginInput{
			Custody:           custody,
			SourceTool:        recall.ToolName,
			ExactMappingValid: true,
		}, map[string]any{
			"view":       result.Record.View,
			"resolution": result.Resolution,
		})
	}
	if result.History != nil || result.Window != nil {
		origin := originForRecallHits(result.Hits)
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
	// query order with complete available bodies, mixed-origin per-record
	// provenance, and bounded partial JSON envelope with advancing continuation.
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

	origin := originForRecallHits(result.Hits)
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

	receipt, err := tools.PublishSaveAs(ctx, tctx, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		minRows := 0
		if len(rows) > 0 {
			minRows = 1
		}
		return scratchexport.FrameJSONRowsEnvelope(rows, ceiling, scratchexport.RowsEnvelopeOptions{
			StartOffset:       0,
			ExplicitLimit:     explicitLimit,
			MinRows:           minRows,
			ProducerTruncated: result.Truncated,
			OriginalTotal:     originalTotal,
		}, builder)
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
		ranges = append(ranges, scratchexport.RangeProvenance{
			RecordIndex:  &idx,
			SourceHandle: hit.Handle,
			SourceTool:   hit.Tool,
			SourcePath:   hit.Path,
			SourceURL:    hit.URL,
			Custody:      custody,
			ExactMapping: true,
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
		ExactMappingValid: true,
		Ranges:            ranges,
	})
}
