package shell

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type unmatchedWrite struct {
	relation recordrelations.Name
	form     recordrelations.WriteFormKind
}

// Every statement that the product's catalog admits is told when it wrote no
// row, except an INSERT of stated values, which always writes one.
func TestAStatementThatWroteNoRowIsTold(t *testing.T) {
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			p := productInsert{rel, op}
			for _, form := range op.Forms {
				var sql string
				switch form.Kind {
				case recordrelations.WriteFormInsert:
					continue
				case recordrelations.WriteFormInsertSelect:
					into, values, _ := strings.Cut(p.statement(), " VALUES (")
					sql = into + " SELECT " + strings.TrimSuffix(values, ")") + " WHERE 0"
				case recordrelations.WriteFormUpdate:
					sql = fmt.Sprintf("UPDATE records.%s SET %[2]s = %[2]s WHERE 0", rel.Name, form.Columns[0])
				case recordrelations.WriteFormDelete:
					sql = fmt.Sprintf("DELETE FROM records.%s WHERE 0", rel.Name)
				}
				t.Run(op.ID+"/"+string(form.Kind), func(t *testing.T) {
					told := toldUnmatched(t, p, sql)
					if want := (unmatchedWrite{rel.Name, form.Kind}); len(told) != 1 || told[0] != want {
						t.Errorf("%s was told as %v, want %v", sql, told, want)
					}
				})
			}
		}
	}
}

// A statement that changed a row of its own transaction wrote one, though the
// transaction then asks for no more rows than before.
func TestAChangeOfANewRowIsNotToldAsUnmatched(t *testing.T) {
	for _, p := range productInserts(t) {
		if p.relation.Name != recordrelations.Plan {
			continue
		}
		told := toldUnmatched(t, p, "BEGIN; "+p.statement()+"; UPDATE records.plan SET label = 'other' WHERE id = 7; COMMIT")
		if len(told) != 0 {
			t.Errorf("told %v of statements that each wrote a row", told)
		}
	}
}

// Only a command whose every statement asks for a change of record rows is no
// more than that, whether or not a row matched.
func TestACommandOfOnlyRecordChangesSaysSo(t *testing.T) {
	const change = "UPDATE plan SET label = 'other' WHERE id = 7"
	for _, p := range productInserts(t) {
		if p.relation.Name != recordrelations.Plan {
			continue
		}
		insert := strings.ReplaceAll(p.statement(), "records.", "")
		for sql, want := range map[string]bool{
			insert:                                 true,
			insert + " RETURNING id":               true,
			change:                                 true,
			"BEGIN; " + insert + "; COMMIT":        true,
			insert + "; SELECT count(*) FROM plan": false,
			"SELECT count(*) FROM plan":            false,
			change + ";\n.tables":                  false,
			"EXPLAIN " + insert:                    false,
			"BEGIN; COMMIT":                        false,
			"CREATE TEMP TABLE t(x); " + insert:    false,
		} {
			t.Run(sql, func(t *testing.T) {
				h := p.host(t)
				p.authorize(h)
				for _, op := range p.relation.Write.Operations {
					h.reach.WriteOperations[op.ID] = true
				}
				var minted any
				res, _, err := h.runWith("op", p.requests(h, &minted), recordsPath, sql)
				testutil.FailErr(t, "run", err)
				if got := res.OnlyChangedRecords(); got != want {
					t.Errorf("only changed records = %v, want %v", got, want)
				}
			})
		}
	}
}

func toldUnmatched(t *testing.T, p productInsert, sql string) (told []unmatchedWrite) {
	t.Helper()
	h := p.host(t)
	p.authorize(h)
	for _, op := range p.relation.Write.Operations {
		h.reach.WriteOperations[op.ID] = true
	}
	var minted any
	requests := p.requests(h, &minted)
	requests.Unmatched = func(_ context.Context, w UnmatchedWrite) {
		told = append(told, unmatchedWrite{w.Relation, w.Form})
	}
	res, _, err := h.runWith("op", requests, recordsPath, strings.ReplaceAll(sql, "records.", ""))
	testutil.FailErr(t, sql, err)
	if !res.OnlyChangedRecords() {
		t.Errorf("%s only asks for a change of records and does not say so", sql)
	}
	return told
}
