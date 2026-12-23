package webresearch

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
)

// selectFetchExportText returns either the exact requested 1-based line slice
// when explicit offset/limit are supplied, or the complete extracted text of
// the cached/fetched document version before inline head-and-map trimming.
func selectFetchExportText(body string, offset, limit int) string {
	if offset <= 0 && limit <= 0 {
		return body
	}
	lines := strings.Split(body, "\n")
	total := len(lines)
	if offset < 1 {
		offset = 1
	}
	start := offset - 1
	if start >= total {
		return ""
	}
	end := start + limit
	if limit <= 0 || end > total {
		end = total
	}
	return strings.Join(lines[start:end], "\n")
}

func exportFetchURLResult(
	ctx context.Context,
	tctx tools.ToolContext,
	rawDest string,
	res FetchURLResult,
	offset, limit int,
	cached bool,
	fallbackInline string,
) (string, error) {
	selected := selectFetchExportText(res.Text, offset, limit)
	origTotal := int64(len(selected))
	totalLines := 0
	if res.Text != "" {
		totalLines = strings.Count(res.Text, "\n") + 1
	}
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyExternal,
		ExternalUntrusted: true,
		SourceTool:        FetchURLToolName,
		SourceURLs:        []string{res.URL},
		ExactMappingValid: true,
	}
	meta := map[string]any{
		"url":         res.URL,
		"status":      res.Status,
		"cached":      cached,
		"total_lines": totalLines,
	}
	var continuation any
	if offset > 0 || limit > 0 {
		start := offset
		if start < 1 {
			start = 1
		}
		meta["requested_offset"] = start
		meta["requested_limit"] = limit
		if limit > 0 && start+limit-1 < totalLines {
			continuation = map[string]any{
				"next_offset": start + limit,
				"total_lines": totalLines,
			}
		}
	}
	if strings.TrimSpace(res.Title) != "" {
		meta["title"] = res.Title
	}
	var formatted string
	formatFn := func(receipt scratchexport.Receipt) (string, error) {
		out, err := scratchexport.FormatSavedEnvelope(receipt, meta)
		if err == nil {
			formatted = out
		}
		return out, err
	}
	fallbackFn := func(exportErr error) string {
		return scratchexport.AttachExportFailure(fallbackInline, rawDest, exportErr)
	}
	receipt, err := tools.PublishSaveAsWithResponse(ctx, tctx, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		framed, fErr := scratchexport.FrameText([]byte(selected), ceiling, false, &origTotal)
		if fErr == nil && continuation != nil {
			framed.Continuation = continuation
		}
		return framed, fErr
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
