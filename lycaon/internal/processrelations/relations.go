// Package processrelations reads the session's command jobs as rows of the records database.
package processrelations

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// Source is one session's view of its handles.
type Source struct {
	SessionID string
	Jobs      *bgprocess.Registry
	Database  db.Handle
}

// Bind attaches the relations this source reads.
func Bind(readers *recordrelations.Readers, commands Source) {
	s := &source{Source: commands}
	readers.ProcessDetails = s.processDetails
	readers.Output = s.output
	readers.OutputBounds = s.outputBounds
	readers.Network = confinementReader(s, networkRows, func(task bgprocess.TaskConfinement) int { return task.NetworkOmitted })
	readers.Confinement = confinementReader(s, confinementRow, func(bgprocess.TaskConfinement) int { return 0 })
	readers.SandboxRefusals = confinementReader(s, refusalRows, unlistedRefusals)
}

// processDetails reports an end that is not recorded yet as unsettled: if the
// app stops before it is, the next start does not know it.
func (s *source) processDetails(ctx context.Context, req recordrelations.Request) ([]recordrelations.ProcessDetailsRow, []recordrelations.Incomplete, error) {
	seen, err := s.look(ctx)
	rows := make([]recordrelations.ProcessDetailsRow, len(seen.details))
	var gaps []recordrelations.Incomplete
	wanted := pinned(req, "id")
	if err == nil {
		seen.report(ctx, recordrelations.ProcessDetails, "id", wanted, true)
	}
	for i, d := range seen.details {
		rows[i] = recordrelations.ProcessDetailsRow{
			Id: d.ID, Incarnation: d.Incarnation, Mode: d.Mode, Command: d.Command,
			ExitCode: integer(d.ExitCode), Signal: optional(d.Signal), Refusals: integer(d.Refusals),
			Reason: optional(string(d.Reason)), Failure: optional(d.Failure), StartedAt: timelayout.Format(d.StartedAt),
			RowUntrusted: true,
		}
		if d.EndedAt != nil {
			rows[i].EndedAt = new(timelayout.Format(*d.EndedAt))
		}
		if d.Quiet != nil {
			rows[i].QuietMs = new(int64(*d.Quiet / time.Millisecond))
		}
		if d.Unrecorded && (len(wanted) == 0 || slices.Contains(wanted, d.ID)) {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: d.ID, Count: 1})
		}
	}
	return rows, gaps, err
}

func (s *source) output(ctx context.Context, req recordrelations.Request) ([]recordrelations.OutputRow, []recordrelations.Incomplete, error) {
	seen, err := s.look(ctx)
	if err != nil {
		return nil, nil, err
	}
	got, err := s.Jobs.Output.Rows(ctx, s.SessionID, seen.output, pinned(req, "task_id")...)
	if err != nil {
		return nil, nil, err
	}
	epoch, ok := req.Equal["epoch"].(string)
	if ok && epoch != got.Epoch {
		// Only the host start that wrote an epoch held it.
		return nil, []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnrecordedHistory, Subject: epoch, Count: 1}}, nil
	}
	seen.report(ctx, recordrelations.Output, "task_id", pinned(req, "task_id"),
		!slices.ContainsFunc(got.Tasks, func(task bgprocess.OutputTask) bool { return task.HeldSeq > 0 }))
	if number, one := req.Equal["seq"].(int64); one && slices.ContainsFunc(got.Rows, func(row bgprocess.OutputRow) bool { return int64(row.Seq) == number }) { //nolint:gosec // A count of chunks fits.
		return outputRows(got), nil, nil
	}
	if _, continued := req.Above["seq"]; continued {
		got = got.ByNumber()
	}
	var gaps []recordrelations.Incomplete
	retained := make([]string, len(got.Tasks))
	for i, task := range got.Tasks {
		retained[i] = task.ID
		gaps = append(gaps, outputGaps(req, task)...)
	}
	return outputRows(got), append(gaps, seen.notRetained(req, retained, seen.outputMissing(req))...), nil
}

// outputBounds reads how far the numbering of the session's output reaches. A
// number in between may belong to a job that no longer holds it; the read of
// that job says so.
func (s *source) outputBounds(ctx context.Context) (recordrelations.Bounds, error) {
	seen, err := s.look(ctx)
	if err != nil {
		return recordrelations.Bounds{}, err
	}
	got, err := s.Jobs.Output.Rows(ctx, s.SessionID, seen.output)
	if err != nil {
		return recordrelations.Bounds{}, err
	}
	latest := int64(got.Through) //nolint:gosec // A count of chunks fits.
	bounds := recordrelations.Bounds{Epoch: got.Epoch, Oldest: latest + 1, Latest: latest}
	if len(got.Rows) > 0 {
		bounds.Oldest = min(bounds.Oldest, int64(got.Rows[0].Seq)) //nolint:gosec // A count of chunks fits.
	}
	return bounds, nil
}

// report tells a waiting statement what is known of the command that it names in
// column: that it ended, so that whole rows are final, or that this session has
// no such command.
func (l look) report(ctx context.Context, relation recordrelations.Name, column string, named []string, whole bool) {
	final := whole && len(named) > 0
	for _, id := range named {
		i := slices.IndexFunc(l.tasks, func(task processruns.Task) bool { return task.ID == id })
		if i < 0 {
			recordrelations.ReportUnbound(ctx, relation, column)
			return
		}
		final = final && l.tasks[i].State == processruns.TaskDone
	}
	unrecorded := slices.ContainsFunc(l.details, func(d processruns.Details) bool { return d.Unrecorded && slices.Contains(named, d.ID) })
	recordrelations.ReportFinal(ctx, relation, final && !unrecorded)
}

func outputRows(got bgprocess.OutputRows) []recordrelations.OutputRow {
	rows := make([]recordrelations.OutputRow, len(got.Rows))
	for i, row := range got.Rows {
		rows[i] = recordrelations.OutputRow{
			Seq:   int64(row.Seq), //nolint:gosec // A count of chunks fits.
			Epoch: got.Epoch, TaskId: row.TaskID, Offset: row.Offset, EndOffset: row.EndOffset, Text: row.Text, RowUntrusted: true,
		}
	}
	return rows
}

// outputGaps counts the bytes of a task that the read asked for and did not
// get: those the host has dropped and those it holds back until they can be
// screened.
func outputGaps(req recordrelations.Request, task bgprocess.OutputTask) []recordrelations.Incomplete {
	first, last := req.Above["end_offset"], task.End+task.Unfinished
	number, fromNumber := req.Above["seq"]
	one, oneNumber := req.Equal["seq"].(int64)
	if oneNumber {
		number, fromNumber = one-1, true
	}
	if fromNumber && number > 0 {
		// What has no number yet comes with a later one.
		last = task.End
	}
	if start, bounded := req.Above["offset"]; bounded {
		first = max(first, start+1)
	}
	if start, one := req.Equal["offset"].(int64); one {
		first, last = max(first, start), min(last, start+1)
	}
	// A bound may lie before the first byte, where nothing can be missing.
	first = max(first, 0)
	dropped, kept := task.Head, task.Held
	if fromNumber && number >= int64(task.Evicted) { //nolint:gosec // A count of chunks fits.
		dropped = 0
	}
	if oneNumber && one < int64(task.HeldSeq) { //nolint:gosec // A count of chunks fits.
		kept = last
	}
	var gaps []recordrelations.Incomplete
	if gone := min(dropped, last) - first; gone > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: task.ID, Count: gone})
	}
	if held := last - max(kept, first); held > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: task.ID, Count: held})
	}
	return gaps
}

// notRetained counts the commands in the statement's view whose job this host
// no longer holds, except those that missing says the read lacks nothing of.
func (l look) notRetained(req recordrelations.Request, retained []string, missing func(taskID string) bool) []recordrelations.Incomplete {
	wanted := pinned(req, "task_id")
	gone := recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory}
	for _, task := range l.tasks {
		// A running row without placement can still be between recording
		// its start and entering the table.
		if _, placed := l.output.Placed[task.ID]; !placed && task.State != processruns.TaskDone {
			continue
		}
		if task.SubState == processruns.SubStateUnavailable || slices.Contains(retained, task.ID) ||
			len(wanted) > 0 && !slices.Contains(wanted, task.ID) || !missing(task.ID) {
			continue
		}
		gone.Count++
		if len(wanted) > 0 {
			gone.Subject = task.ID
		}
	}
	if gone.Count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{gone}
}

// outputMissing says whether the read asked for output of a command this host
// has let go. A number belongs to one run of the app, so a command of an
// earlier run lacks nothing from this run's.
func (l look) outputMissing(req recordrelations.Request) func(taskID string) bool {
	first := req.Above["seq"] + 1
	if one, ok := req.Equal["seq"].(int64); ok {
		first = max(first, one)
	}
	_, thisRun := req.Equal["epoch"]
	return func(taskID string) bool {
		last, ours := l.output.Placed[taskID]
		if ours {
			return int64(last) >= first //nolint:gosec // A count of chunks fits.
		}
		return !thisRun
	}
}

// confinementReader reads one relation of the retained jobs. omitted counts
// what the host saw of a job and had no room to keep.
func confinementReader[R any](s *source, project func(bgprocess.TaskConfinement) []R, omitted func(bgprocess.TaskConfinement) int) func(context.Context, recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]R, []recordrelations.Incomplete, error) {
		seen, err := s.look(ctx)
		if err := cmp.Or(err, seen.confinementErr); err != nil {
			return nil, nil, err
		}
		wanted := pinned(req, "task_id")
		var rows []R
		var gaps []recordrelations.Incomplete
		var retained []string
		for _, task := range seen.confinements {
			if len(wanted) > 0 && !slices.Contains(wanted, task.TaskID) {
				continue
			}
			retained = append(retained, task.TaskID)
			rows = append(rows, project(task)...)
			if count := omitted(task); count > 0 {
				gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: task.TaskID, Count: int64(count)})
			}
		}
		return rows, append(gaps, seen.notRetained(req, retained, func(string) bool { return true })...), nil
	}
}

func networkRows(task bgprocess.TaskConfinement) []recordrelations.NetworkRow {
	rows := make([]recordrelations.NetworkRow, len(task.Network))
	for i, host := range task.Network {
		rows[i] = recordrelations.NetworkRow{
			TaskId: task.TaskID, Host: host.Host, Port: int64(host.Port), Transport: host.Transport,
			RequestMethod: host.RequestMethod, RequestPath: host.RequestPath,
			Outcome: optional(host.Outcome), Allowed: flag(host.Allowed), Inherited: flag(host.Inherited),
			Attempts: int64(host.Attempts), DialError: optional(host.DialError), RowUntrusted: true,
		}
		if host.ResponseStatus != 0 {
			rows[i].ResponseStatus = new(int64(host.ResponseStatus))
		}
		if held := host.Detection; held != nil {
			rows[i].RulePack, rows[i].RuleId, rows[i].RuleTitle = optional(held.PackID), optional(held.RuleID), optional(held.RuleTitle)
		}
	}
	return rows
}

func confinementRow(task bgprocess.TaskConfinement) []recordrelations.ConfinementRow {
	r := task.Report
	row := recordrelations.ConfinementRow{
		TaskId: task.TaskID, Confined: flag(r.Confined), HostExecution: flag(r.HostExecution),
		NetworkMode: optional(r.NetworkMode), NetworkPosture: optional(r.NetworkPosture), BoundaryRefusal: optional(r.BoundaryRefusal),
		SocksProxy: flag(r.SocksProxy), ProcessControl: flag(r.ProcessControl), CredentialStore: flag(r.CredentialStore),
		LocalListen: flag(r.ListenGranted), LocalListenPorts: list(r.ListenPorts),
		LoopbackConnect: flag(r.LoopbackGranted), LoopbackConnectPorts: list(r.LoopbackPorts),
		SettledProcesses: int64(task.SettledProcesses),
		RefusalWitness:   optional(string(r.SandboxRefusalWitness)),
	}
	if !r.SandboxRefusalsLost {
		row.SandboxRefusalsOmitted = new(int64(r.SandboxRefusalsOmitted))
	}
	if downloaded := r.RemotePackageExecution; downloaded != nil {
		row.RemotePackageEnvironment = optional(downloaded.Environment)
		row.RemotePackageHosts, row.RemotePackageReadPaths = list(downloaded.AllowedHosts), list(downloaded.ApprovedReadPaths)
	}
	return []recordrelations.ConfinementRow{row}
}

func refusalRows(task bgprocess.TaskConfinement) []recordrelations.SandboxRefusalsRow {
	rows := make([]recordrelations.SandboxRefusalsRow, len(task.Report.SandboxRefusals))
	for i, refusal := range task.Report.SandboxRefusals {
		rows[i] = refusalRow(task.TaskID, refusal)
	}
	return rows
}

// unlistedRefusals counts the refusals past the listed ones, and those that
// were lost as one.
func unlistedRefusals(task bgprocess.TaskConfinement) int {
	if task.Report.SandboxRefusalsLost {
		return task.Report.SandboxRefusalsOmitted + 1
	}
	return task.Report.SandboxRefusalsOmitted
}

func refusalRow(taskID string, r confine.SandboxRefusal) recordrelations.SandboxRefusalsRow {
	return recordrelations.SandboxRefusalsRow{
		TaskId: taskID, Operation: r.Operation, Target: r.Target, Process: r.Process, Count: int64(r.Count),
		Recovery: string(r.Recovery), Grant: optional(r.Grant), Layer: optional(string(r.Layer)),
		PeerRefusal: string(r.PeerRefusal), OwnSocketReference: optional(r.OwnSocketReference), RowUntrusted: true,
	}
}

// pinned returns the value a read asks for by equality, if it names one.
func pinned(req recordrelations.Request, column string) []string {
	if value, ok := req.Equal[column].(string); ok {
		return []string{value}
	}
	return nil
}

func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func integer(value *int) *int64 {
	if value == nil {
		return nil
	}
	return new(int64(*value))
}

func flag(set bool) int64 {
	if set {
		return 1
	}
	return 0
}

// list encodes values for json_each, sorted, or nothing for none.
func list[T cmp.Ordered](values []T) *string {
	if len(values) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(slices.Sorted(slices.Values(values))) //nolint:errchkjson // Ports and paths always encode.
	return new(string(encoded))
}
