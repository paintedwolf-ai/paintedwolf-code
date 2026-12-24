package schema

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// QueryTables lists the tables and views that a query can name on their own, in
// name order. The generated relation catalog holds the list for readers that
// must not open a database.
func QueryTables() ([]recordrelations.QueryTable, error) {
	objects, err := manifest()
	if err != nil {
		return nil, err
	}
	uses := map[string]int{}
	var all []recordrelations.QueryTable
	for _, o := range objects {
		if o.Kind == Index {
			continue
		}
		uses[o.Name]++
		database := recordrelations.RootDatabase
		if o.Records {
			database = recordrelations.RecordsDatabase
		}
		all = append(all, recordrelations.QueryTable{Name: o.Name, Database: database})
	}
	all = slices.DeleteFunc(all, func(t recordrelations.QueryTable) bool { return uses[t.Name] > 1 })
	slices.SortFunc(all, func(a, b recordrelations.QueryTable) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}
