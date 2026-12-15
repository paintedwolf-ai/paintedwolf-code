package toolapi

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/guidance"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	scanExportPageSize = 200
	scanExportMaxPages = 250
)

func (v ResultViews) exportScanFindingsJSONL(
	ctx context.Context,
	tctx tools.ToolContext,
	rawDest string,
	scanIDs []string,
	req scanbase.QueryRequest,
	coord scanbase.ScanCoordinator,
	rejectFmt *guidance.StaticRejectFormatter,
) (string, error) {
	explicitPage := req.Limit > 0 || req.Offset > 0 || req.Cursor != ""

	var (
		allFindings       []api.SecurityFinding
		firstResp         *api.ScanQueryResponse
		lastResp          *api.ScanQueryResponse
		producerTruncated bool
	)

	queryOnce := func(q scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
		if len(scanIDs) > 1 {
			return v.queryScanPack(ctx, scanIDs, q)
		}
		return coord.Query(ctx, q)
	}

	if explicitPage {
		resp, err := queryOnce(req)
		if err != nil {
			return "", scanbase.MapDrilldownReject(err, rejectFmt)
		}
		firstResp, lastResp = resp, resp
		allFindings = resp.Findings
		producerTruncated = resp.Truncated
	} else {
		pageReq := req
		pageReq.Limit = scanExportPageSize
		for range scanExportMaxPages {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			resp, err := queryOnce(pageReq)
			if err != nil {
				return "", scanbase.MapDrilldownReject(err, rejectFmt)
			}
			if firstResp == nil {
				firstResp = resp
			}
			lastResp = resp
			allFindings = append(allFindings, resp.Findings...)
			if !resp.Truncated || resp.NextCursor == "" {
				producerTruncated = resp.Truncated
				break
			}
			pageReq.Cursor = resp.NextCursor
			producerTruncated = true
		}
	}

	rows := make([]json.RawMessage, 0, len(allFindings))
	for _, f := range allFindings {
		raw, err := literaljson.Marshal(f)
		if err != nil {
			return "", err
		}
		rows = append(rows, json.RawMessage(raw))
	}

	var totalPtr *int64
	if firstResp != nil && firstResp.TotalMatch >= 0 {
		total := int64(firstResp.TotalMatch)
		totalPtr = &total
	}

	tools.MarkSaveAsHandled(ctx)
	receipt, err := tools.PublishSaveAs(ctx, tctx, rawDest, 0, scratchexport.OriginInput{
		Custody:           scratchexport.CustodyLocal,
		SourceTool:        "recall",
		ExactMappingValid: true,
	}, func(ceiling int64) (scratchexport.FramedPayload, error) {
		return scratchexport.FrameJSONL(rows, ceiling, producerTruncated, totalPtr)
	})
	if err != nil {
		fallback, marshalErr := marshalDrilldownJSON(firstResp)
		if marshalErr != nil {
			return "", err
		}
		return scratchexport.AttachExportFailure(fallback, rawDest, err), nil
	}

	meta := map[string]any{
		"view":        "scan.findings",
		"scan_ids":    scanIDs,
		"total_match": 0,
	}
	if firstResp != nil {
		meta["scan_id"] = firstResp.ScanID
		meta["total_match"] = firstResp.TotalMatch
	}
	if lastResp != nil && lastResp.NextCursor != "" {
		meta["next_cursor"] = lastResp.NextCursor
	}
	return scratchexport.FormatSavedEnvelope(receipt, meta)
}
