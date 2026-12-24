package shell

import (
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// readRelations states what a statement reads. A plan that only explains a
// statement, or inspects the schema, reads no records.
func readRelations(p *admit.Plan, servedBy func(name string) []string, read *toolcontract.DatabaseStatement) {
	if p.Explain != 0 {
		return
	}
	shape := admit.ClassifySelect(p)
	relations, other := recordRelationsRead(p, shape, servedBy)
	for _, rel := range relations {
		read.Relations = append(read.Relations, string(rel.Name))
	}
	read.OtherTables = other
	read.Reshaped = !shape.PlainSelect
}

// missingEvidence joins the gaps the record readers counted with the gaps the
// statement's other sources reported, once per relation and reason.
func missingEvidence(coverage []recordsql.CoverageRecord, deps proof) []toolcontract.MissingEvidence {
	var out []toolcontract.MissingEvidence
	at := map[[2]string]int{}
	add := func(relation, reason string, count int64) {
		key := [2]string{relation, reason}
		if i, ok := at[key]; ok {
			out[i].Count += count
			return
		}
		at[key] = len(out)
		out = append(out, toolcontract.MissingEvidence{Relation: relation, Reason: reason, Count: count})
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

// count adds one delivered row to the statement's total, when it has one.
func (c *rowCreditPlan) count(values []any) {
	if c == nil || c.tally == nil {
		return
	}
	t := c.tally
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
