package recall

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// heldCalls reads the calls this session started. It names each result and
// never carries its body, which observations and observation_lines authorize.
func (r relationReader) heldCalls(ctx context.Context, req recordrelations.Request) ([]recordrelations.HeldCallsRow, []recordrelations.Incomplete, error) {
	sessionID := r.caller.Topology.SessionID
	calls, err := r.heldRecords(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	results := map[string]string{}
	if req.Reads("result_handle") {
		recorded, err := r.recorded(ctx, recordrelations.Request{}, Scope{Sessions: []string{sessionID}})
		if err != nil {
			return nil, nil, err
		}
		for _, o := range recorded {
			if o.heldCall != "" && o.mintedWith == "" && r.rootVisible(o.rootID) {
				results[o.heldCall] = o.handle
			}
		}
	}
	out := make([]recordrelations.HeldCallsRow, 0, len(calls))
	var gaps []recordrelations.Incomplete
	for _, call := range calls {
		stopped := call.StopAsked
		if call.State == processruns.HeldRunning && r.caller.Stopping != nil {
			stopped = r.caller.Stopping(call.ID)
		}
		row := recordrelations.HeldCallsRow{
			HeldId: call.ID, Tool: call.Tool, State: string(call.State), Outcome: optional(string(call.Outcome)),
			Stopped: flag(stopped), StartedAt: timelayout.Format(call.StartedAt),
		}
		end := time.Now()
		if call.EndedAt != nil {
			end = *call.EndedAt
			row.SettledAt = optional(timelayout.Format(end))
		}
		row.ElapsedMs = max(0, end.Sub(call.StartedAt).Milliseconds())
		if len(call.RejectionCodes) > 0 {
			codes, err := json.Marshal(call.RejectionCodes)
			if err != nil {
				return nil, nil, fmt.Errorf("encode codes of %s: %w", call.ID, err)
			}
			row.RejectionCodes = optional(string(codes))
		}
		if call.State == processruns.HeldSettled {
			row.ResultHandle = optional(results[call.ID])
			if req.Reads("result_handle") && row.ResultHandle == nil && call.Outcome == processruns.OutcomeSucceeded {
				gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: call.ID, Count: 1})
			}
		}
		out = append(out, row)
	}
	return out, gaps, nil
}

func (r relationReader) heldRecords(ctx context.Context, sessionID string) ([]processruns.HeldCall, error) {
	tx, err := r.beginRead(ctx)
	if err != nil {
		return nil, fmt.Errorf("read held calls: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return processruns.HeldCalls(ctx, tx, sessionID)
}

// settledOnly dates each held call's result by the call's end, and leaves out a
// result whose call has not ended yet.
func (r relationReader) settledOnly(ctx context.Context, recorded []observation) ([]observation, error) {
	ended := map[string]map[string]time.Time{}
	out := recorded[:0]
	for _, o := range recorded {
		if o.heldCall != "" {
			times, read := ended[o.deliveredIn]
			if !read {
				calls, err := r.heldRecords(ctx, o.deliveredIn)
				if err != nil {
					return nil, err
				}
				times = map[string]time.Time{}
				for _, call := range calls {
					if call.EndedAt != nil {
						times[call.ID] = *call.EndedAt
					}
				}
				ended[o.deliveredIn] = times
			}
			end, ok := times[o.heldCall]
			if !ok {
				continue
			}
			// Only a completed call leaves a recorded result.
			o.createdAt, o.outcome = timelayout.Format(end), string(api.ToolResultOutcomeCompleted)
		}
		out = append(out, o)
	}
	return out, nil
}
