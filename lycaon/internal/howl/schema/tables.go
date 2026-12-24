package schema

import (
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Table is one table or view a query can name on its own. A name that both the
// folder databases and the session records use is not among them, because it
// does not say which database it means.
type Table struct {
	Name     string
	Database recordrelations.Database
}

var tables = sync.OnceValues(func() ([]Table, error) {
	objects, err := manifest()
	if err != nil {
		return nil, err
	}
	uses := map[string]int{}
	var all []Table
	for _, o := range objects {
		if o.Kind == Index {
			continue
		}
		uses[o.Name]++
		database := recordrelations.RootDatabase
		if o.Records {
			database = recordrelations.RecordsDatabase
		}
		all = append(all, Table{Name: o.Name, Database: database})
	}
	all = slices.DeleteFunc(all, func(t Table) bool { return uses[t.Name] > 1 })
	slices.SortFunc(all, func(a, b Table) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
})

// Tables returns every table in name order.
func Tables() ([]Table, error) {
	all, err := tables()
	return slices.Clone(all), err
}

// LookupTable returns the table with this name.
func LookupTable(name string) (Table, bool) {
	all, err := tables()
	if err != nil {
		return Table{}, false
	}
	i, found := slices.BinarySearchFunc(all, name, func(t Table, name string) int { return strings.Compare(t.Name, name) })
	if !found {
		return Table{}, false
	}
	return all[i], true
}
