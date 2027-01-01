package watchqueries

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// relationPlaces are the places of a statement where a second relation may
// stand. The optimizer drops some of them, which must not drop them from what
// is watched.
var relationPlaces = map[string]string{
	"joined":            "SELECT 1 FROM %[1]s AS a JOIN %[2]s AS b",
	"left joined":       "SELECT 1 FROM %[1]s AS a LEFT JOIN %[2]s AS b ON 0",
	"derived":           "SELECT 1 FROM %[1]s AS a, (SELECT count(*) AS n FROM %[2]s) AS b WHERE b.n > 0",
	"scalar subquery":   "SELECT 1 FROM %[1]s WHERE (SELECT count(*) FROM %[2]s) > 0",
	"exists":            "SELECT 1 FROM %[1]s WHERE EXISTS (SELECT 1 FROM %[2]s)",
	"not exists":        "SELECT 1 FROM %[1]s WHERE NOT EXISTS (SELECT 1 FROM %[2]s)",
	"in":                "SELECT 1 FROM %[1]s WHERE 1 IN (SELECT 1 FROM %[2]s)",
	"selected":          "SELECT (SELECT count(*) FROM %[2]s) FROM %[1]s",
	"grouped condition": "SELECT count(*) FROM %[1]s HAVING count(*) > (SELECT count(*) FROM %[2]s)",
	"common table":      "WITH b AS (SELECT 1 AS n FROM %[2]s) SELECT 1 FROM %[1]s, b",
	"second branch":     "SELECT 1 FROM %[1]s UNION ALL SELECT 1 FROM %[2]s",
	"excluded branch":   "SELECT 1 FROM %[1]s EXCEPT SELECT 2 FROM %[2]s",
	"nested":            "SELECT 1 FROM %[1]s WHERE EXISTS (SELECT 1 WHERE EXISTS (SELECT 1 FROM (SELECT 1 FROM %[2]s)))",
}

type revisionInput struct{ store, table, contract string }

func declaredInputs(relations ...recordrelations.Relation) map[revisionInput]bool {
	out := map[revisionInput]bool{}
	for _, relation := range relations {
		for _, input := range relation.Watch.RevisionInputs {
			out[revisionInput{input.Store, input.Table, string(input.Contract)}] = true
		}
	}
	return out
}

func admittedInputs(analysis *sqlshape.Analysis) map[revisionInput]bool {
	out := map[revisionInput]bool{}
	for _, input := range analysis.RevisionInputs {
		out[revisionInput{input.Store, input.Table, string(input.Contract)}] = true
	}
	return out
}

// needsQualifiers reports a relation whose rows a statement has to narrow, to a
// kind or to times of day, before the host knows when they change.
func needsQualifiers(t *testing.T, catalog sqlshape.CatalogView, relation recordrelations.Relation) bool {
	t.Helper()
	spec, ok := catalog.LookupRelation("main", string(relation.Name))
	if !ok {
		t.Fatalf("no watch contract for %s", relation.Name)
	}
	return spec.QuestionRelation || spec.Generated
}

// A deterministic statement is admitted exactly when every relation it names
// can be watched, and it then watches the inputs of each, wherever they stand.
func TestAdmissionWatchesEveryRelationOfTheStatement(t *testing.T) {
	f := newWatchReadFixture(t, oneRowReaders(false, nil), everyRecordKind()...)
	first := map[string]recordrelations.Relation{}
	for _, relation := range subscribableRelations() {
		if _, ok := first[f.operand(relation)]; !ok && !needsQualifiers(t, f.catalog, relation) {
			first[f.operand(relation)] = relation
		}
	}
	for _, relation := range recordrelations.All() {
		outer, ok := first[f.operand(relation)]
		if relation.Watch == nil || !ok {
			continue
		}
		for place, form := range relationPlaces {
			statement := fmt.Sprintf(form, outer.Name, relation.Name)
			analysis, refusal := f.admit(t, f.request(f.operand(relation), statement))
			if reason := relation.Watch.UnwatchableReason; reason != "" {
				if refusal == nil || string(refusal.CatalogReason) != string(reason) {
					t.Errorf("%s, %s: refusal %+v, want %s", relation.Name, place, refusal, reason)
				}
				continue
			}
			if needsQualifiers(t, f.catalog, relation) {
				if refusal == nil {
					t.Errorf("%s, %s: admitted without a kind or a time", relation.Name, place)
				}
				continue
			}
			if refusal != nil {
				t.Errorf("%s, %s: refused %+v", relation.Name, place, refusal)
				continue
			}
			if got, want := admittedInputs(analysis), declaredInputs(outer, relation); !maps.Equal(got, want) {
				t.Errorf("%s, %s: watches %v, want %v", relation.Name, place, got, want)
			}
		}
	}
	for place, form := range relationPlaces {
		statement := fmt.Sprintf(form, "scan_runs", "(SELECT random() AS r FROM scan_runs)")
		if _, refusal := f.admit(t, f.request(f.root, statement)); refusal == nil || !strings.EqualFold(refusal.Function, "random") {
			t.Errorf("random(), %s: refusal %+v", place, refusal)
		}
	}
}
