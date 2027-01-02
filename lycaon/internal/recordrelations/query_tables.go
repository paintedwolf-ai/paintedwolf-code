package recordrelations

import (
	"slices"
	"strings"
)

// QueryTable is one table or view a query can name on its own. A name that both
// the folder databases and the session records use is not among them, because it
// does not say which database it means.
type QueryTable struct {
	Name     string
	Database Database
}

// QueryTables returns every table in name order.
func QueryTables() []QueryTable { return slices.Clone(queryTables) }

// IsQueryTable reports whether name is one of QueryTables.
func IsQueryTable(name string) bool {
	_, found := QueryTableDatabase(name)
	return found
}

// QueryTableDatabase returns the database that holds the query table name.
func QueryTableDatabase(name string) (Database, bool) {
	at, found := slices.BinarySearchFunc(queryTables, name, func(t QueryTable, name string) int { return strings.Compare(t.Name, name) })
	if !found {
		return "", false
	}
	return queryTables[at].Database, true
}
