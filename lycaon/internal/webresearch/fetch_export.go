package webresearch

import (
	"context"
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
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyExternal,
		ExternalUntrusted: true,
		SourceTool:        FetchURLToolName,
		SourceURLs:        []string{res.URL},
		ExactMappingValid: true,
	}
	receipt, err := tools.PublishSaveAs(ctx, tctx, rawDest, 0, origin, func(ceiling int64) (scratchexport.FramedPayload, error) {
		return scratchexport.FrameText([]byte(selected), ceiling, res.Truncated, &origTotal)
	})
	if err != nil {
		return scratchexport.AttachExportFailure(fallbackInline, rawDest, err), nil
	}
	meta := map[string]any{
		"url":    res.URL,
		"status": res.Status,
		"cached": cached,
	}
	if strings.TrimSpace(res.Title) != "" {
		meta["title"] = res.Title
	}
	if res.Truncated {
		meta["producer_truncated"] = true
	}
	return scratchexport.FormatSavedEnvelope(receipt, meta)
}
