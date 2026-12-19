package toolapi

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lycaon/lycaon/internal/guidance"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
	explicitPage bool,
	coord scanbase.ScanCoordinator,
	rejectFmt *guidance.StaticRejectFormatter,
) (string, error) {
	effect, replayed, preErr := tools.PreflightSaveAs(ctx, tctx, "recall", rawDest)
	if preErr != nil {
		return "", preErr
	}
	if replayed != nil {
		return tools.FormatReplayedSaveAs(replayed)
	}
	rawDest = effect.RelPath

	cursorReq := req
	if len(scanIDs) > 1 {
		cursorReq.ScanID = scanPackIdentity(scanIDs)
	}

	startOffset := max(req.Offset, 0)
	if req.Cursor != "" {
		dec, err := scanbase.DecodeQueryCursor(cursorReq, req.Cursor)
		if err != nil {
			return "", scanbase.MapDrilldownReject(err, rejectFmt)
		}
		startOffset = max(dec, 0)
	}

	collected, err := v.collectScanFindingsForExport(ctx, scanIDs, req, explicitPage, coord, rejectFmt)
	if err != nil {
		return "", err
	}
	pinnedRevision := collected.pinnedRevision
	allFindings := collected.allFindings
	firstResp := collected.firstResp
	lastResp := collected.lastResp
	producerTruncated := collected.producerTruncated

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
	var resumeCursor string
	var resumeOffset *int

	var formatted string
	formatFn := func(receipt scratchexport.Receipt) (string, error) {
		meta := map[string]any{
			"view":        "scan.findings",
			"scan_ids":    scanIDs,
			"total_match": 0,
		}
		if firstResp != nil {
			meta["scan_id"] = firstResp.ScanID
			meta["total_match"] = firstResp.TotalMatch
		}
		if pinnedRevision != "" {
			meta["inventory_revision"] = pinnedRevision
		}
		if resumeCursor != "" {
			meta["next_cursor"] = resumeCursor
			if resumeOffset != nil {
				meta["next_offset"] = *resumeOffset
			}
		} else if lastResp != nil && lastResp.Truncated && lastResp.NextCursor != "" {
			meta["next_cursor"] = lastResp.NextCursor
		}
		out, err := scratchexport.FormatSavedEnvelope(receipt, meta)
		if err == nil {
			formatted = out
		}
		return out, err
	}
	fallbackFn := func(exportErr error) string {
		fallback, marshalErr := marshalDrilldownJSON(firstResp)
		if marshalErr != nil {
			return scratchexport.AttachExportFailure("{}", rawDest, exportErr)
		}
		return scratchexport.AttachExportFailure(fallback, rawDest, exportErr)
	}

	receipt, err := tools.PublishSaveAsWithResponse(ctx, tctx, rawDest, 0, scratchexport.OriginInput{
		Custody:           scratchexport.CustodyLocal,
		SourceTool:        "recall",
		ExactMappingValid: false,
	}, func(ceiling int64) (scratchexport.FramedPayload, error) {
		framed, frameErr := scratchexport.FrameJSONL(rows, ceiling, producerTruncated, totalPtr)
		if frameErr != nil {
			return scratchexport.FramedPayload{}, frameErr
		}
		// When quota/ceiling drops rows, compute continuation strictly from the
		// first omitted row (startOffset + included) rather than lastResp.NextCursor
		// so resuming never skips or duplicates findings.
		if framed.ExportTruncated && framed.Rows != nil {
			firstOmitted := startOffset + int(*framed.Rows)
			token, encErr := scanbase.EncodeQueryCursor(cursorReq, firstOmitted)
			if encErr != nil {
				return scratchexport.FramedPayload{}, encErr
			}
			resumeCursor = token
			resumeOffset = &firstOmitted
			framed.Continuation = scratchexport.PartialContinuation{
				NextOffset: firstOmitted,
				NextCursor: token,
			}
		}
		return framed, nil
	}, formatFn, fallbackFn)
	if err != nil {
		if errors.Is(err, scratchexport.ErrOutcomePersistence) && receipt.SavedPath != "" {
			if formatted != "" {
				return formatted, nil
			}
			return formatFn(receipt)
		}
		return fallbackFn(err), nil
	}
	if formatted != "" {
		return formatted, nil
	}
	return formatFn(receipt)
}

func (v ResultViews) pinScanInventoryRevision(ctx context.Context, coord scanbase.ScanCoordinator, scanIDs []string) (string, error) {
	if len(scanIDs) == 0 {
		return "", nil
	}
	readScan := func(id string) (*api.CodeScan, error) {
		if len(scanIDs) > 1 && v.Reads != nil {
			return v.Reads.Get(ctx, id)
		}
		if coord != nil {
			return coord.Get(ctx, id)
		}
		return nil, nil
	}
	scans := make([]api.CodeScan, 0, len(scanIDs))
	for _, id := range scanIDs {
		rec, err := readScan(id)
		if err != nil {
			return "", err
		}
		if rec == nil {
			return "", &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectNotFound, Data: map[string]any{"scan_id": id}}
		}
		if rec.Status != api.CodeScanStatusComplete {
			return "", &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectNotComplete, Data: map[string]any{"scan_id": id, "status": string(rec.Status)}}
		}
		scans = append(scans, *rec)
	}
	return scanfindings.InventoryRevision(scans)
}

type collectedScanFindings struct {
	pinnedRevision    string
	allFindings       []api.SecurityFinding
	firstResp         *api.ScanQueryResponse
	lastResp          *api.ScanQueryResponse
	producerTruncated bool
}

func (v ResultViews) collectScanFindingsForExport(
	ctx context.Context,
	scanIDs []string,
	req scanbase.QueryRequest,
	explicitPage bool,
	coord scanbase.ScanCoordinator,
	rejectFmt *guidance.StaticRejectFormatter,
) (collectedScanFindings, error) {
	queryOnce := func(q scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
		if len(scanIDs) > 1 {
			return v.queryScanPack(ctx, scanIDs, q)
		}
		return coord.Query(ctx, q)
	}
	var out collectedScanFindings
	if explicitPage {
		resp, err := queryOnce(req)
		if err != nil {
			return out, scanbase.MapDrilldownReject(err, rejectFmt)
		}
		out.firstResp, out.lastResp = resp, resp
		out.allFindings = resp.Findings
		out.producerTruncated = resp.Truncated
		return out, nil
	}
	rev, err := v.pinScanInventoryRevision(ctx, coord, scanIDs)
	if err != nil {
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	}
	out.pinnedRevision = rev
	pageReq := req
	pageReq.Limit = scanExportPageSize
	expectedTotal := -1
	for range scanExportMaxPages {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		resp, err := queryOnce(pageReq)
		if err != nil {
			return out, scanbase.MapDrilldownReject(err, rejectFmt)
		}
		if out.firstResp == nil {
			out.firstResp = resp
			expectedTotal = resp.TotalMatch
		} else if resp.TotalMatch != expectedTotal {
			return out, &toolrejection.ToolReject{
				Code: "SCAN_INVENTORY_STALE",
				Data: map[string]any{
					"reason":         "scan finding count changed during all-rows export",
					"expected_total": expectedTotal,
					"observed_total": resp.TotalMatch,
				},
			}
		}
		out.lastResp = resp
		out.allFindings = append(out.allFindings, resp.Findings...)
		if !resp.Truncated || resp.NextCursor == "" {
			out.producerTruncated = resp.Truncated
			break
		}
		pageReq.Cursor = resp.NextCursor
		out.producerTruncated = true
	}
	if out.pinnedRevision != "" {
		afterRev, err := v.pinScanInventoryRevision(ctx, coord, scanIDs)
		if err != nil {
			return out, &toolrejection.ToolReject{
				Code: "SCAN_INVENTORY_STALE",
				Data: map[string]any{"reason": "scan visibility changed during all-rows export"},
			}
		}
		if afterRev != out.pinnedRevision {
			return out, &toolrejection.ToolReject{
				Code: "SCAN_INVENTORY_STALE",
				Data: map[string]any{
					"inventory_revision": afterRev,
					"expected_revision":  out.pinnedRevision,
				},
			}
		}
	}
	return out, nil
}
