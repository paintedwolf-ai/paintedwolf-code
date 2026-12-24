package schema

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// RecordRead is the statement that reads rel's evidence unchanged where every
// named column equals its value: the columns that identify a row, then its
// content. It is empty when the relation carries no evidence, lacks a named
// column, or requires one that where leaves out.
func RecordRead(name recordrelations.Name, where map[string]string) string {
	rel, ok := recordrelations.Lookup(string(name))
	if !ok || !rel.Evidence.Carried() || len(where) == 0 {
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
	at := slices.IndexFunc(objects, func(o Object) bool { return o.Name == string(name) })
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
	return "SELECT " + strings.Join(rel.Evidence.Columns(), ", ") + " FROM " + string(name) + " WHERE " + strings.Join(equal, " AND ")
}

// CitedRecordRead is the RecordRead of the one row a record source names by its
// escaped identity.
func CitedRecordRead(relation, identity string) string {
	rel, ok := recordrelations.Lookup(relation)
	parts := strings.Split(identity, "/")
	if !ok || len(parts) != len(rel.Evidence.Identity) {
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
