package schema

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RecordRead is the statement that reads rel unchanged where every named
// column equals its value: for evidence, the columns that identify a row, then
// its content; for a host listing, which carries none, every column. It is
// empty when evidence is read without naming a row, or when where names a
// column the relation lacks or leaves out one it requires. A read that names its
// columns returns those and may list every row.
func RecordRead(name recordrelations.Name, where map[string]string, only ...string) string {
	rel, ok := recordrelations.Lookup(string(name))
	if !ok || rel.Evidence.Carried() && len(where) == 0 && len(only) == 0 {
		return ""
	}
	for _, required := range rel.Requires {
		if _, given := where[required.Column]; !given {
			return ""
		}
	}
	objects, err := manifest()
	if err != nil {
		return ""
	}
	at := slices.IndexFunc(objects, func(o Object) bool {
		return o.Name == string(name) && o.Records == (rel.Database == recordrelations.RecordsDatabase)
	})
	if at < 0 {
		return ""
	}
	equal := make([]string, 0, len(where))
	for _, column := range slices.Sorted(maps.Keys(where)) {
		position := objects[at].Position(column)
		if position < 0 {
			return ""
		}
		literal := "'" + strings.ReplaceAll(where[column], "'", "''") + "'"
		// A reader receives the constant as written, before column affinity.
		if objects[at].Columns[position].Type == "INTEGER" {
			value, err := strconv.ParseInt(where[column], 10, 64)
			if err != nil {
				return ""
			}
			literal = strconv.FormatInt(value, 10)
		}
		equal = append(equal, column+" = "+literal)
	}
	columns := rel.Evidence.Columns()
	switch {
	case len(only) > 0:
		columns = only
		for _, column := range only {
			if position := objects[at].Position(column); position < 0 || objects[at].Columns[position].Hidden {
				return ""
			}
		}
	case !rel.Evidence.Carried():
		columns = nil
		for _, column := range objects[at].Columns {
			if !column.Hidden {
				columns = append(columns, column.Name)
			}
		}
	}
	statement := "SELECT " + strings.Join(columns, ", ") + " FROM " + string(name)
	if len(equal) > 0 {
		statement += " WHERE " + strings.Join(equal, " AND ")
	}
	return statement
}

// CitedRecordRead is the RecordRead of the one row a record source names by its
// escaped identity.
func CitedRecordRead(relation, identity string) string {
	if identity == "" {
		return ""
	}
	rel, ok := recordrelations.Lookup(relation)
	parts := strings.Split(identity, "/")
	if !ok || len(rel.Arguments) > 0 || len(parts) != len(rel.Evidence.Identity) {
		return ""
	}
	where := make(map[string]string, len(parts))
	for i, column := range rel.Evidence.Identity {
		value, err := url.PathUnescape(parts[i])
		if err != nil {
			return ""
		}
		where[column] = value
	}
	return RecordRead(rel.Name, where)
}
