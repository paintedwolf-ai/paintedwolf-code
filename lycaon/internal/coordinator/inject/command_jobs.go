package inject

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/toolschema"
)

const maxCommandLedgerLineRunes = 64

// WaitSchemaAllowsProcessDone reports whether a projected wait tool schema
// accepts until_complete with conditions[].handles and conditions[].kind == "process_done".
func WaitSchemaAllowsProcessDone(waitSchema map[string]any) bool {
	return waitSchemaAllowsCondition(waitSchema, "process_done")
}

func waitSchemaAllowsCondition(waitSchema map[string]any, condition string) bool {
	return waitSchema != nil &&
		toolschema.SchemaAcceptsField(waitSchema, "until_complete") &&
		toolschema.SchemaAcceptsField(waitSchema, "conditions.handles") &&
		toolschema.SchemaAcceptsEnumValue(waitSchema, "conditions.kind", condition)
}

// RenderCommandJobsBlock renders the host ledger of command jobs and held calls
// for a turn. Each sentence renders only in the states it is true for.
func RenderCommandJobsBlock(
	ctx context.Context,
	renderer *prompts.InjectRenderer,
	reader prompts.Reader,
	projectedWaitSchema map[string]any,
	sessionID string,
	jobs []bgprocess.JobSnapshot,
	held []heldcall.Running,
	now time.Time,
	surface string,
) string {
	if renderer == nil || !reader.Valid() || len(jobs)+len(held) == 0 {
		return ""
	}
	offered := reader.Offered()
	waitOffered := slices.Contains(offered, "wait")
	vars := commandJobsVars(jobs, held, now, waitOffered && WaitSchemaAllowsProcessDone(projectedWaitSchema))
	vars["wait_watch_match_allowed"] = waitOffered && waitSchemaAllowsCondition(projectedWaitSchema, "watch_match")
	vars["watch_control_offered"] = slices.Contains(offered, "watch_control")
	block, err := anchor.RenderInformWithReader(
		ctx, anchor.InjectCommandJobs, anchor.MatchContext{Surface: surface, SessionID: sessionID},
		renderer, reader, vars,
	)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(block)
}

// commandJobsVars are the ledger's facts: one row per job or held call, and
// which kinds are present, so each sentence is conditioned on its own state.
func commandJobsVars(jobs []bgprocess.JobSnapshot, held []heldcall.Running, now time.Time, waitProcessDoneAllowed bool) map[string]any {
	rows := make([]map[string]any, 0, len(jobs)+len(held))
	running, exited, watched, unwatchedWait := false, false, false, false
	for _, job := range jobs {
		row := map[string]any{"handle": job.Handle, "origin_tool": job.OriginTool, "exited": job.Exited}
		if len(job.Stages) > 0 {
			row["command"] = commandLedgerLine(job.Stages[0].Command)
		}
		if job.Exited {
			exited = true
			row["exit_code"], row["refusals_unknown"] = job.ExitCode, job.Refusals == nil
			if job.Refusals != nil {
				row["refusals"] = *job.Refusals
			}
			rows = append(rows, row)
			continue
		}
		running = true
		row["mode"], row["elapsed"] = job.Mode, now.Sub(job.StartedAt).Round(time.Second).String()
		if job.Timeout > 0 {
			row["deadline_in"] = max(job.StartedAt.Add(job.Timeout).Sub(now).Round(time.Second), 0).String()
		}
		if wh := strings.TrimSpace(job.WatchHandle); wh != "" {
			row["watch_handle"] = wh
			watched = true
		} else {
			unwatchedWait = true
		}
		rows = append(rows, row)
	}
	for _, call := range held {
		rows = append(rows, map[string]any{
			"handle": call.Handle, "mode": "held", "origin_tool": call.Tool,
			"elapsed": call.Elapsed.Round(time.Second).String(),
		})
		unwatchedWait = true
	}
	return map[string]any{
		"jobs":                      rows,
		"has_running":               running,
		"has_exited":                exited,
		"has_held":                  len(held) > 0,
		"has_watched":               watched,
		"has_unwatched_wait":        unwatchedWait,
		"wait_process_done_allowed": waitProcessDoneAllowed,
	}
}

// commandLedgerLine keeps each ledger row on one line: a multiline statement's
// lines are joined by single spaces, then fit within the row bound.
func commandLedgerLine(command string) string {
	lines := strings.FieldsFunc(strings.ToValidUTF8(command, "�"), func(r rune) bool { return r == '\n' || r == '\r' })
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return runeclamp.Fit(strings.Join(slices.DeleteFunc(lines, func(line string) bool { return line == "" }), " "), maxCommandLedgerLineRunes)
}
