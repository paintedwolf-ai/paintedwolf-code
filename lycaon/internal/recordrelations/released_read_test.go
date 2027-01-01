package recordrelations

import (
	"slices"
	"testing"
)

// Every kind of call gets the one query that answers it, in the database of the
// folder that its path is in.
func TestACallOfAReleasedToolBecomesItsQuery(t *testing.T) {
	relations := []Relation{
		{Name: "marks", Database: RecordsDatabase, ReleasedReads: map[string][]ReleasedRead{"find": {{
			Select: []string{"id", "note"}, Newest: "id", Limit: "count",
			Where: []ReadCondition{{Column: "kind", Argument: "kinds", Optional: true}, {Column: "open", Is: 1}, {Column: "area", Argument: "area", Default: "all"}},
		}}}},
		{Name: "pieces", Database: RootDatabase, ReleasedReads: map[string][]ReleasedRead{"show": {
			{Only: map[string][]string{"mode": {"", "list"}, "at": {""}}, Select: []string{"path"}, Distinct: true},
			{Only: map[string][]string{"mode": {"", "one"}}, Select: []string{"body_path"}, Opens: true, Oldest: "line", Where: []ReadCondition{
				{Column: "line", Argument: "first", Compare: ">=", Optional: true},
				{Column: "path", Argument: "at", File: true},
				{Column: "old", Argument: "old", From: &ReadLookup{Relation: "marks", Column: "parent", Key: "id", Argument: "new"}},
			}},
		}}},
	}
	place := func(path string) (string, string, bool) {
		if path == "elsewhere" {
			return "", "", false
		}
		return `"$db/a.db"`, path, true
	}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		sql        string
		database   string
		opens      bool
		unplaced   []string
	}{
		{"values, a fixed value, a default and a bound", "find", map[string]any{"kinds": []any{"a", "b's"}, "count": float64(5), "view": "wide"},
			"SELECT id, note FROM marks\nWHERE kind IN ('a', 'b''s') AND open = 1 AND area = 'all'\nORDER BY id DESC\nLIMIT 5;", "", false, []string{"view"}},
		{"no bound that is not a number", "find", map[string]any{"count": "1; DROP"},
			"SELECT id, note FROM marks\nWHERE open = 1 AND area = 'all'\nORDER BY id DESC;", "", false, []string{"count"}},
		{"a call without arguments", "show", nil, "SELECT DISTINCT path FROM pieces;", `"$db/a.db"`, false, nil},
		{"a path, a range and a value found in another row", "show", map[string]any{"at": "x's.go", "first": float64(3), "new": "v2"},
			"SELECT body_path FROM pieces\nWHERE path = 'x''s.go' AND line >= 3 AND old = (SELECT parent FROM marks WHERE id = 'v2' LIMIT 1)\nORDER BY line;", `"$db/a.db"`, true, nil},
		{"the value itself", "show", map[string]any{"mode": "one", "at": "x", "old": "v1", "new": "v2"},
			"SELECT body_path FROM pieces\nWHERE path = 'x' AND old = 'v1'\nORDER BY line;", `"$db/a.db"`, true, []string{"new"}},
		{"a needed argument is absent", "show", map[string]any{"at": "x"}, "", "", false, nil},
		{"a folder that cannot be read", "show", map[string]any{"at": "elsewhere", "old": "v1"}, "", "", false, nil},
		{"a kind of call without rows", "show", map[string]any{"mode": "other"}, "", "", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := readForCall(relations, tc.tool, tc.args, place)
			if ok != (tc.sql != "") || got.SQL != tc.sql || got.Database != tc.database || got.Opens != tc.opens || ok && !got.Reads || !slices.Equal(got.Unplaced, tc.unplaced) {
				t.Errorf("got %v %+v", ok, got)
			}
		})
	}
}
