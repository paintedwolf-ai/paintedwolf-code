package guidance

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/rowsecrets"
	"github.com/lycaon/lycaon/pkg/api"
)

// RowWrites is what one write did in one relation. A repeated fact has the same
// Write and counts once.
type RowWrites struct {
	Relation      recordrelations.Name
	Write         string
	Changed, Same int
	// Unmatched is the form of a statement that succeeded and wrote no row.
	Unmatched recordrelations.WriteFormKind
	// Existing names the rows that an unmatched UPDATE or DELETE could have
	// meant, when the relation's service can.
	Existing string
}

// WithRowWrites adds what writes did in record relations.
func (f ToolResultFacts) WithRowWrites(writes ...RowWrites) ToolResultFacts {
	out := slices.Clone(f.RowWrites)
	for _, w := range writes {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	f.RowWrites = out
	return f
}

// WithResultWorkers adds the states of workers whose results rows were about.
func (f ToolResultFacts) WithResultWorkers(states ...api.ResultWorkerState) ToolResultFacts {
	out := slices.Clone(f.ResultWorkers)
	for _, state := range states {
		if state != (api.ResultWorkerState{}) && !slices.Contains(out, state) {
			out = append(out, state)
		}
	}
	f.ResultWorkers = out
	return f
}

// WithScratchWorkers adds workers that were started to write only in their scratch.
func (f ToolResultFacts) WithScratchWorkers(names ...string) ToolResultFacts {
	out := slices.Clone(f.ScratchWorkers)
	for _, name := range names {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	f.ScratchWorkers = out
	return f
}

// WithReadBeforeLanding records project paths that this command read after
// queuing a landing and before that landing ran at command end.
func (f ToolResultFacts) WithReadBeforeLanding(paths ...string) ToolResultFacts {
	out := slices.Clone(f.ReadBeforeLanding)
	for _, p := range paths {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	f.ReadBeforeLanding = out
	return f
}

// RenderRowFacts says what the rows of a call did, what became of them and how
// the workers stand whose results they were about.
func RenderRowFacts(f ToolResultFacts) []string {
	lines := append(RenderRowWrites(f.RowWrites), RenderRecordOutcomeNotices(f.RecordOutcomeNotices)...)
	if unknown := RenderRecordOutcomeUnknown(f); unknown != "" {
		lines = append(lines, unknown)
	}
	for _, state := range f.ResultWorkers {
		if state.WorkerStoppedWithWorkLeft {
			lines = append(lines, strings.ReplaceAll(recordrelations.ResultWorker.Stopped, "{worker}", state.Worker))
		}
		if state.WorkerStateUnavailable {
			lines = append(lines, recordrelations.ResultWorker.Unread)
		}
	}
	for _, name := range f.ScratchWorkers {
		lines = append(lines, strings.ReplaceAll(recordrelations.ResultWorker.Scratch, "{worker}", name))
	}
	if len(f.ReadBeforeLanding) > 0 && recordrelations.AfterCommand.ReadBeforeLanding != "" {
		shown, more := ShownNames(f.ReadBeforeLanding)
		quoted := make([]string, len(shown))
		for i, p := range shown {
			quoted[i] = "`" + p + "`"
		}
		paths := strings.Join(quoted, ", ")
		if more > 0 {
			paths += fmt.Sprintf(" and %d more", more)
		}
		lines = append(lines, strings.ReplaceAll(recordrelations.AfterCommand.ReadBeforeLanding, "{paths}", paths))
	}
	return lines
}

// TakeRowFacts moves out what rows did and what the host says about them.
func (f *ToolResultFacts) TakeRowFacts() ToolResultFacts {
	taken := ToolResultFacts{
		HostNote: f.HostNote, WorkflowAdvanced: f.WorkflowAdvanced, RowWrites: f.RowWrites, RowSecrets: f.RowSecrets,
		RecordOutcomeNotices: f.RecordOutcomeNotices, RecordOutcomesUnknown: f.RecordOutcomesUnknown, RecordOutcomeUnknownRelations: f.RecordOutcomeUnknownRelations,
		ResultWorkers: f.ResultWorkers, ScratchWorkers: f.ScratchWorkers, ReadBeforeLanding: f.ReadBeforeLanding,
	}
	f.HostNote, f.WorkflowAdvanced, f.RowWrites, f.RowSecrets = "", nil, nil, rowsecrets.Found{}
	f.RecordOutcomeNotices, f.RecordOutcomesUnknown, f.RecordOutcomeUnknownRelations = nil, false, nil
	f.ResultWorkers, f.ScratchWorkers, f.ReadBeforeLanding = nil, nil, nil
	return taken
}

// RenderRowWrites says for each relation what the writes did there, and for each
// form of statement that wrote no row that it did not.
func RenderRowWrites(writes []RowWrites) []string {
	var lines []string
	add := func(line string) {
		if line != "" && !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	for _, w := range writes {
		changed, same := 0, 0
		for _, other := range writes {
			if other.Relation == w.Relation {
				changed, same = changed+other.Changed, same+other.Same
			}
		}
		add(rowsChanged(w.Relation, changed, same))
	}
	for _, w := range writes {
		if rel, ok := recordrelations.Lookup(string(w.Relation)); ok && w.Unmatched != "" {
			add(unmatchedWrite(rel, w.Unmatched, w.Existing))
		}
	}
	return lines
}

// rowsChanged says how many rows of a relation a call changed, and how many
// already held what it asked for. It is empty when there are neither.
func rowsChanged(name recordrelations.Name, changed, same int) string {
	var parts []string
	for _, part := range []struct {
		text  string
		count int
	}{{recordrelations.RowCounts.Changed, changed}, {recordrelations.RowCounts.Same, same}} {
		if part.count > 0 {
			parts = append(parts, strings.NewReplacer("{relation}", string(name), "{count}", strconv.Itoa(part.count)).Replace(part.text))
		}
	}
	return strings.Join(parts, "; ")
}

// unmatchedWrite says that a statement of form succeeded on a relation and wrote no
// row, with the rows that an UPDATE or DELETE could have meant and the query for
// them.
func unmatchedWrite(rel recordrelations.Relation, form recordrelations.WriteFormKind, existing string) string {
	text, verb := recordrelations.UnmatchedRows.Change, "UPDATE"
	switch form {
	case recordrelations.WriteFormInsert, recordrelations.WriteFormInsertSelect:
		text, existing = recordrelations.UnmatchedRows.Add, ""
	case recordrelations.WriteFormDelete:
		verb = "DELETE FROM"
	case recordrelations.WriteFormUpdate:
	}
	if existing != "" {
		text += " " + recordrelations.UnmatchedRows.Rows
	}
	query := `sqlite3 "$db/` + recordrelations.RecordsName + `" "SELECT * FROM ` + string(rel.Name) + ` LIMIT 20"`
	return strings.NewReplacer("{form}", verb, "{relation}", string(rel.Name), "{query}", query, "{rows}", existing).Replace(text)
}
