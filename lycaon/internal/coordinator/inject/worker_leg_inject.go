package inject

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RenderWorkerLegInject renders inject/worker-leg.md for worker L3 prepend.
func RenderWorkerLegInject(ctx context.Context, renderer *prompts.InjectRenderer, reader prompts.Reader, sessionID string, legCtx WorkerLegContext) (string, error) {
	if renderer == nil {
		return "", fmt.Errorf("inject renderer not configured")
	}
	data := BuildWorkerLegInjectData(legCtx)
	vars := WorkerLegInjectToMap(data)
	vars["can_write_path_reservations"] = reader.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormInsert, "path") &&
		reader.CanWriteRecordRelation(recordrelations.PathReservations, recordrelations.WriteFormDelete)
	if vars["can_write_path_reservations"] == true || reader.CanReadRecordRelation(recordrelations.SharedFindings) {
		vars["records_operand"] = prompts.RecordsOperand(reader)
	}
	block, err := anchor.RenderInformWithReader(ctx, anchor.InjectWorkerLeg, anchor.MatchContext{Surface: "worker", SessionID: sessionID}, renderer, reader, vars)
	if err != nil {
		return "", err
	}
	block = strings.TrimSpace(block)
	if block == "" {
		return "", nil
	}
	if !strings.Contains(block, WorkerLegInjectSentinel) {
		return "", fmt.Errorf("worker-leg inject missing sentinel %q", WorkerLegInjectSentinel)
	}
	return block, nil
}
