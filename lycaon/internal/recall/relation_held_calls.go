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

// States of a held call.
const (
	heldRunning = "running"
	heldStopped = "stopped"
	heldSettled = "settled"
	heldLost    = "lost"
)

func heldState(task processruns.Task) (string, error) {
	if task.State == processruns.TaskRunning {
		return heldRunning, nil
	}
	switch task.SubState {
	case processruns.SubStateExited:
		return heldSettled, nil
	case processruns.SubStateStopped:
		return heldStopped, nil
	case processruns.SubStateLost:
		return heldLost, nil
	case processruns.SubStateUnavailable:
	}
	return "", fmt.Errorf("held call %s ended as %q", task.ID, task.SubState)
}

// heldCalls reads the calls this session started. It names each result and
// never carries its body, which observations and observation_lines authorize.
func (r relationReader) heldCalls(ctx context.Context, req recordrelations.Request) ([]recordrelations.HeldCallsRow, []recordrelations.Incomplete, error) {
	sessionID := r.caller.Topology.SessionID
	tasks, details, err := r.processRuns(ctx, sessionID)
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
	var out []recordrelations.HeldCallsRow
	var gaps []recordrelations.Incomplete
	for _, task := range tasks {
		if task.Kind != processruns.KindHeldCall {
			continue
		}
		state, err := heldState(task)
		if err != nil {
			return nil, nil, err
		}
		detail := details[task.ID]
		row := recordrelations.HeldCallsRow{
			HeldId: task.ID, Tool: detail.Tool, State: state, Outcome: optional(string(task.Outcome)),
			Stopped:   flag(state == heldStopped || state == heldRunning && r.caller.Stopping != nil && r.caller.Stopping(task.ID)),
			StartedAt: timelayout.Format(detail.StartedAt),
		}
		end := time.Now()
		if detail.EndedAt != nil {
			end = *detail.EndedAt
			row.SettledAt = optional(timelayout.Format(end))
		}
		row.ElapsedMs = max(0, end.Sub(detail.StartedAt).Milliseconds())
		if len(detail.RejectionCodes) > 0 {
			codes, err := json.Marshal(detail.RejectionCodes)
			if err != nil {
				return nil, nil, fmt.Errorf("encode codes of %s: %w", task.ID, err)
			}
			row.RejectionCodes = optional(string(codes))
		}
		if state == heldSettled {
			row.ResultHandle = optional(results[task.ID])
			if req.Reads("result_handle") && row.ResultHandle == nil && task.Outcome == processruns.OutcomeSucceeded {
				gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: task.ID, Count: 1})
			}
		}
		out = append(out, row)
	}
	return out, gaps, nil
}

// processRuns reads the session's tasks and their details in one snapshot.
func (r relationReader) processRuns(ctx context.Context, sessionID string) ([]processruns.Task, map[string]processruns.Details, error) {
	tx, err := r.beginRead(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("read held calls: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	tasks, err := processruns.Tasks(ctx, tx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	all, err := processruns.ReadDetails(ctx, tx, sessionID, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	details := make(map[string]processruns.Details, len(all))
	for _, detail := range all {
		details[detail.ID] = detail
	}
	return tasks, details, nil
}

// settledOnly dates each held call's result by the call's end, and leaves out a
// result whose call has not ended yet.
func (r relationReader) settledOnly(ctx context.Context, recorded []observation) ([]observation, error) {
	ended := map[string]map[string]processruns.Details{}
	out := recorded[:0]
	for _, o := range recorded {
		if o.heldCall != "" {
			calls, read := ended[o.sessionID]
			if !read {
				var err error
				if _, calls, err = r.processRuns(ctx, o.sessionID); err != nil {
					return nil, err
				}
				ended[o.sessionID] = calls
			}
			end := calls[o.heldCall].EndedAt
			if end == nil {
				continue
			}
			// Only a completed call leaves a recorded result.
			o.createdAt, o.outcome = timelayout.Format(*end), string(api.ToolResultOutcomeCompleted)
		}
		out = append(out, o)
	}
	return out, nil
}
