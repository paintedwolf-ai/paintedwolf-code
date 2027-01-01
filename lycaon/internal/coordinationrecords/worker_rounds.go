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

// A stopped job cannot read instructions intended for its successor.
func (d Deps) roundHistory(ctx context.Context, workerID string) ([]workerrecords.Round, []workerrecords.Message, error) {
	rounds, messages, err := d.Workers.WorkerRounds(ctx, workerID)
	if err != nil || !d.IsWorker || d.WorkerJobID == "" || workerID != strings.TrimSpace(d.WorkerID) {
		return rounds, messages, err
	}
	stop, err := d.Workers.JobStop(ctx, d.WorkerJobID)
	if err != nil || stop == nil {
		return rounds, messages, err
	}
	messages = slices.DeleteFunc(slices.Clone(messages), func(m workerrecords.Message) bool {
		return m.RecipientRole == workerrecords.RoleWorker && m.Seq > stop.MessageSeq
	})
	return rounds, messages, nil
}

// A round without messages and a message between rounds each have their own row.
func (d Deps) readWorkerRounds(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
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
		if !d.topology().CanSeeCoordinationRow(recordrelations.WorkerRounds, w.ID, "") {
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
		rounds, messages, err := d.roundHistory(ctx, w.ID)
		if err != nil {
			return nil, nil, err
		}
		states, err := d.Workers.MessageStates(ctx, w.ID)
		if err != nil {
			return nil, nil, err
		}
		var decide map[string][]recordrelations.Name
		if d.Results != nil {
			if decide, err = d.Results.DecideWith(ctx, d.effectiveRootSession(), w, rounds); err != nil {
				return nil, nil, err
			}
		}
		out, err = d.appendRoundHistory(out, w, rounds, messages, states, decide)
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

func (d Deps) appendRoundHistory(out []recordrelations.WorkerRoundsRow, w workerrecords.Worker, rounds []workerrecords.Round, messages []workerrecords.Message, states map[int64]workerrecords.MessageState, decide map[string][]recordrelations.Name) ([]recordrelations.WorkerRoundsRow, error) {
	base := recordrelations.WorkerRoundsRow{WorkerId: w.ID, AgentType: strPtr(w.AgentType), ScopeMode: strPtr(api.TaskScopeMode(w.ScopeMode))}
	byRound := make(map[int64][]workerrecords.Message)
	for _, m := range messages {
		if m.RoundOrdinal == 0 {
			out = append(out, d.messageRow(base, m, states[m.Seq]))
		} else {
			byRound[m.RoundOrdinal] = append(byRound[m.RoundOrdinal], m)
		}
	}
	for _, r := range rounds {
		row := base
		row.Round = int64Ptr(r.Ordinal)
		row.Settled = int64Ptr(boolInt64(r.SettledAt != ""))
		row.StartedBy = strPtr(r.StartedBy)
		row.NextRefused = strPtr(r.NextRefused)
		if r.NextRound != 0 {
			row.NextRound = int64Ptr(r.NextRound)
		}
		if changed := r.Changed(); changed != nil {
			row.Changed = int64Ptr(boolInt64(*changed))
		}
		row.ResultHandle = strPtr(r.ResultID)
		row.OverlayId = row.ResultHandle
		if with, known := decide[r.ResultID]; known {
			row.DecideWith = jsonPtr(append([]recordrelations.Name{}, with...))
		}
		row.CreatedAt = r.CreatedAt
		if len(byRound[r.Ordinal]) == 0 {
			out = append(out, row)
		}
		for _, m := range byRound[r.Ordinal] {
			out = append(out, d.messageRow(row, m, states[m.Seq]))
		}
		delete(byRound, r.Ordinal)
	}
	if len(byRound) > 0 {
		return nil, fmt.Errorf("worker %s has messages for missing rounds", w.ID)
	}
	return out, nil
}

func (d Deps) messageRow(row recordrelations.WorkerRoundsRow, m workerrecords.Message, state workerrecords.MessageState) recordrelations.WorkerRoundsRow {
	row.Unread = int64Ptr(boolInt64(d.unreadBy(m, state)))
	row.ReadState = strPtr(state.Read)
	row.ReadAt = strPtr(state.ReadAt)
	if state.OpenedRound != 0 && state.OpenedRound != m.RoundOrdinal {
		row.OpenedRound = int64Ptr(state.OpenedRound)
	}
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
		row.ReplyState = &m.ReplyState
	}
	row.CreatedAt = m.CreatedAt
	row.RowUntrusted = m.Body != ""
	return row
}
