package coordinationrecords

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A round without messages and a message between rounds each have their own row.
func (d Deps) readWorkerRounds(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
	workerID := strings.TrimSpace(d.WorkerID)
	if d.IsWorker && workerID == "" {
		return nil, nil, nil
	}
	recs, err := d.Workers.WorkerRecords(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, nil, err
	}
	filterID, _ := req.Equal["worker_id"].(string)
	filterOverlay, _ := req.Equal["overlay_id"].(string)
	filterResult, _ := req.Equal["result_handle"].(string)
	var out []recordrelations.WorkerRoundsRow
	excludedByID := false
	for _, w := range recs {
		if filterID != "" && w.ID != filterID {
			continue
		}
		if d.IsWorker && w.ID != workerID {
			if filterOverlay == "" && filterResult == "" {
				if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerRounds, req, w.ID) {
					excludedByID = true
				}
				continue
			}
			rounds, _, err := d.Workers.WorkerRounds(ctx, w.ID)
			if err != nil {
				return nil, nil, err
			}
			for _, r := range rounds {
				if recordrelations.MatchesRequestedWorkerRecordID(recordrelations.WorkerRounds, req, w.ID, r.ResultID, r.ResultID) {
					excludedByID = true
					break
				}
			}
			continue
		}
		rounds, messages, err := d.Workers.WorkerRounds(ctx, w.ID)
		if err != nil {
			return nil, nil, err
		}
		out, err = appendRoundHistory(out, w, rounds, messages)
		if err != nil {
			return nil, nil, err
		}
	}
	slices.SortFunc(out, func(a, b recordrelations.WorkerRoundsRow) int {
		return cmp.Or(cmp.Compare(a.WorkerId, b.WorkerId), compareOrdinal(a.Round, b.Round), compareOrdinal(a.Seq, b.Seq))
	})
	return out, recordrelations.WithheldWorkerRecord(recordrelations.WorkerRounds, req, excludedByID), nil
}

func compareOrdinal(a, b *int64) int {
	switch {
	case a == b:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	default:
		return cmp.Compare(*a, *b)
	}
}

func appendRoundHistory(out []recordrelations.WorkerRoundsRow, w workerrecords.Worker, rounds []workerrecords.Round, messages []workerrecords.Message) ([]recordrelations.WorkerRoundsRow, error) {
	base := recordrelations.WorkerRoundsRow{WorkerId: w.ID, AgentType: strPtr(w.AgentType), ScopeMode: strPtr(api.TaskScopeMode(w.ScopeMode))}
	byRound := make(map[int64][]workerrecords.Message)
	for _, m := range messages {
		if m.RoundOrdinal == 0 {
			out = append(out, messageRow(base, m))
		} else {
			byRound[m.RoundOrdinal] = append(byRound[m.RoundOrdinal], m)
		}
	}
	for _, r := range rounds {
		row := base
		row.Round = int64Ptr(r.Ordinal)
		row.Settled = int64Ptr(boolInt64(r.SettledAt != ""))
		if changed := r.Changed(); changed != nil {
			row.Changed = int64Ptr(boolInt64(*changed))
		}
		row.ResultHandle = strPtr(r.ResultID)
		row.OverlayId = row.ResultHandle
		row.CreatedAt = r.CreatedAt
		if len(byRound[r.Ordinal]) == 0 {
			out = append(out, row)
		}
		for _, m := range byRound[r.Ordinal] {
			out = append(out, messageRow(row, m))
		}
		delete(byRound, r.Ordinal)
	}
	if len(byRound) > 0 {
		return nil, fmt.Errorf("worker %s has messages for missing rounds", w.ID)
	}
	return out, nil
}

func messageRow(row recordrelations.WorkerRoundsRow, m workerrecords.Message) recordrelations.WorkerRoundsRow {
	row.Seq = int64Ptr(m.Seq)
	row.FromActor = strPtr(string(m.SenderRole))
	row.Text = strPtr(m.Body)
	row.NeedsReply = boolInt64(m.NeedsReply)
	if len(m.ReplyTo) > 0 {
		if raw, err := json.Marshal(m.ReplyTo); err == nil {
			s := string(raw)
			row.ReplyTo = &s
		}
	}
	if m.ReplyState != "" {
		row.ReplyState = strPtr(string(m.ReplyState))
	}
	row.CreatedAt = m.CreatedAt
	row.RowUntrusted = m.Body != ""
	return row
}
