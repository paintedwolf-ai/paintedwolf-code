package shell

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// readRelations returns the bound relations p reads, from which its card, its
// citations and its message reads all follow. A saved namesake is never one.
func readRelations(p *admit.Plan, shape admit.SelectShape, servedBy func(string) []string, read *api.CommandDatabaseStatement) []evidenceRead {
	var relations []evidenceRead
	nonRecordRead := map[string]bool{}
	for obj := range p.Reads {
		db := admit.Fold(obj.DB)
		rel, ok := recordrelations.Lookup(obj.Name)
		if !ok || !slices.Contains(servedBy(obj.Name), db) {
			if read != nil {
				read.OtherTables = true
			}
			if obj.DB != "" {
				nonRecordRead[admit.Fold(obj.Name)] = true
			}
			continue
		}
		relations = addEvidenceRead(relations, rel, db)
	}
	// Column-free virtual-table aggregates such as SELECT count(*) FROM messages
	// do not fire SQLite AuthRead per column; fall back to FROM-clause table
	// references a schema serves when not shadowed by a non-record read.
	for name, ref := range shape.Tables {
		if nonRecordRead[name] {
			continue
		}
		rel, ok := recordrelations.Lookup(name)
		if !ok {
			continue
		}
		for _, db := range servedBy(name) {
			if n, _ := ref.CountForSchema(db, p.Unqualified(name) == db); n > 0 {
				relations = addEvidenceRead(relations, rel, db)
			}
		}
	}
	slices.SortFunc(relations, func(a, b evidenceRead) int {
		return strings.Compare(string(a.relation.Name), string(b.relation.Name))
	})
	if read != nil {
		for _, item := range relations {
			read.Relations = append(read.Relations, string(item.relation.Name))
		}
		read.Reshaped = !slices.ContainsFunc(read.Relations, shape.SuppliesRows)
		read.Limited = shape.Limited
	}
	return relations
}

// missingEvidence joins the gaps the record readers counted with the gaps the
// statement's other sources reported, once per relation and reason.
func missingEvidence(coverage []recordsql.CoverageRecord, deps proof) []api.CommandRelationGap {
	var out []api.CommandRelationGap
	at := map[[2]string]int{}
	add := func(relation, reason string, count int64) {
		key := [2]string{relation, reason}
		if i, ok := at[key]; ok {
			out[i].Count += count
			return
		}
		at[key] = len(out)
		out = append(out, api.CommandRelationGap{Relation: relation, Reason: reason, Count: count})
	}
	for _, c := range coverage {
		add(string(c.Entry.Relation), string(c.Entry.Reason), c.Entry.Count)
	}
	for _, src := range deps.ordered() {
		if src.Reason != "" {
			add(src.Relation, src.Reason, 0)
		}
	}
	return out
}

// recordTally sums a relation's declared count column over the delivered rows.
type recordTally struct {
	sum, level, whole int
	counts            map[string]int64
	partial           bool
}

// planTally finds the columns of a declared total among the unmodified output
// columns. Without all of them the statement states no total.
func planTally(rel recordrelations.Relation, columns map[string]int) *recordTally {
	total := rel.Presentation.Total
	if total == nil {
		return nil
	}
	sum, hasSum := columns[admit.Fold(total.Sum)]
	level, hasLevel := columns[admit.Fold(total.Level)]
	whole, hasWhole := columns[admit.Fold(total.Whole)]
	if !hasSum || !hasLevel || !hasWhole {
		return nil
	}
	return &recordTally{sum: sum, level: level, whole: whole, counts: map[string]int64{}}
}

// tallyRow adds one delivered row to the statement's total, when it has one, and
// keeps the finished work that the row names.
func (r *rowPlans) tallyRow(values []any) {
	if r == nil {
		return
	}
	r.noteEnds(values)
	if r.credit.tally == nil {
		return
	}
	t := r.credit.tally
	n, counted := values[t.sum].(int64)
	whole, _ := values[t.whole].(int64)
	if !counted || whole != 1 {
		t.partial = true
		return
	}
	level, _ := values[t.level].(string)
	t.counts[level] += n
}

func (t *recordTally) totals() map[string]int64 {
	if t == nil || t.partial || len(t.counts) == 0 {
		return nil
	}
	return t.counts
}
