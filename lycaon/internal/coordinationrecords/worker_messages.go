package coordinationrecords

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// workerMessages calls each for every message of kind that the reader may see,
// in the order in which each worker got or sent them.
func (d Deps) workerMessages(ctx context.Context, relation recordrelations.Name, req recordrelations.Request, kind workerrecords.MessageKind, each func(workerrecords.Message, workerrecords.MessageState, []workerrecords.Round)) ([]recordrelations.Incomplete, error) {
	recs, err := d.Workers.WorkerRecords(ctx, d.effectiveRootSession())
	if err != nil {
		return nil, err
	}
	filterID, _ := req.Equal["worker_id"].(string)
	excluded := false
	for _, w := range recs {
		if filterID != "" && w.ID != filterID {
			continue
		}
		if !d.topology().CanSeeCoordinationRow(relation, w.ID, "") {
			excluded = excluded || recordrelations.MatchesRequestedWorkerRecordID(relation, req, w.ID)
			continue
		}
		rounds, messages, err := d.roundHistory(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		states, err := d.Workers.MessageStates(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(messages, func(a, b workerrecords.Message) int { return cmp.Compare(a.Seq, b.Seq) })
		for _, m := range messages {
			if m.Kind == kind {
				each(m, states[m.Seq], rounds)
			}
		}
	}
	return recordrelations.WithheldWorkerRecord(relation, req, excluded), nil
}

func (d Deps) readNotes(ctx context.Context, req recordrelations.Request) ([]recordrelations.NotesRow, []recordrelations.Incomplete, error) {
	var out []recordrelations.NotesRow
	incomplete, err := d.workerMessages(ctx, recordrelations.Notes, req, workerrecords.MessageNote, func(m workerrecords.Message, _ workerrecords.MessageState, _ []workerrecords.Round) {
		row := recordrelations.NotesRow{
			NoteId: m.ID, WorkerId: m.WorkerID, Seq: int64Ptr(m.Seq), Round: optionalOrdinal(m.RoundOrdinal), Text: m.Body,
			NeedsReply: boolInt64(m.NeedsReply), CreatedAt: strPtr(m.CreatedAt), RowUntrusted: m.Body != "",
		}
		if len(m.ReplyTo) > 0 {
			if raw, err := json.Marshal(m.ReplyTo); err == nil {
				row.ReplyTo = strPtr(string(raw))
			}
		}
		out = append(out, row)
	})
	return out, incomplete, err
}

func (d Deps) readInstructions(ctx context.Context, req recordrelations.Request) ([]recordrelations.InstructionsRow, []recordrelations.Incomplete, error) {
	var out []recordrelations.InstructionsRow
	incomplete, err := d.workerMessages(ctx, recordrelations.Instructions, req, workerrecords.MessageInstruction, func(m workerrecords.Message, state workerrecords.MessageState, rounds []workerrecords.Round) {
		round := cmp.Or(state.OpenedRound, m.RoundOrdinal)
		// An instruction to a working worker waited for it, also when a later round then began with it.
		outcome := api.WorkerInstructOutcomeQueued
		if state.OpenedRound != 0 && state.OpenedRound == m.RoundOrdinal {
			outcome = api.WorkerInstructOutcomeStarted
		}
		var job string
		if i := slices.IndexFunc(rounds, func(r workerrecords.Round) bool { return r.Ordinal == round }); i >= 0 {
			job = rounds[i].JobID
		}
		out = append(out, recordrelations.InstructionsRow{
			InstructionId: m.ID, WorkerId: m.WorkerID, Text: m.Body, Seq: int64Ptr(m.Seq),
			Outcome: strPtr(string(outcome)), Round: optionalOrdinal(round), JobId: strPtr(job), CreatedAt: strPtr(m.CreatedAt), RowUntrusted: m.Body != "",
		})
	})
	return out, incomplete, err
}

func optionalOrdinal(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return int64Ptr(n)
}
