package shell

import (
	"slices"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// endColumn is an output column that names work whose end its row shows.
type endColumn struct {
	at   int
	work recordrelations.Work
}

func planEnds(cols []sqlite.ColumnInfo, servedBy func(name string) []string) []endColumn {
	var out []endColumn
	for i, col := range cols {
		table := schema.Fold(col.TableName)
		rel, ok := recordrelations.Lookup(table)
		if ok && rel.ShowsEnd.Declared() && schema.Fold(col.OriginName) == schema.Fold(rel.ShowsEnd.ID) && slices.Contains(servedBy(table), schema.Fold(col.DatabaseName)) {
			out = append(out, endColumn{at: i, work: rel.ShowsEnd.Work})
		}
	}
	return out
}

func (r *rowPlans) noteEnds(values []any) {
	for _, col := range r.endColumns {
		if id, ok := values[col.at].(string); ok {
			r.ends = addEnd(r.ends, recordrelations.End{Work: col.work, ID: id})
		}
	}
}

func addEnd(ends []recordrelations.End, end recordrelations.End) []recordrelations.End {
	if slices.Contains(ends, end) {
		return ends
	}
	return append(ends, end)
}

// noteShownEnds adds the work whose end a statement's delivered rows showed: what
// they name, and what the statement chose by name. Rows that wait for a commit
// show nothing yet.
func (s *session) noteShownEnds(plans rowPlans, rows int) {
	if rows == 0 || s.store.tx.dirty {
		return
	}
	for _, end := range slices.Concat(plans.ends, s.records.Ends()) {
		s.result.ShownEnds = addEnd(s.result.ShownEnds, end)
	}
}
