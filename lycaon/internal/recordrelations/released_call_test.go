package recordrelations

import (
	"slices"
	"testing"
)

func releasedCallRelations() []Relation {
	agent := WriteColumnSpec{Authority: ColumnAgent}
	return []Relation{{
		Name: "things", Columns: []string{"id", "state", "label", "detail", "note"},
		Write: &WriteSpec{
			Columns: map[string]WriteColumnSpec{
				"id": {Authority: ColumnHost}, "state": agent, "label": agent, "note": agent,
				"detail": {Authority: ColumnAgent, Shape: ShapeJSON},
			},
			Operations: []WriteOperation{
				{ID: "things.insert", Forms: []WriteFormSpec{{Kind: WriteFormInsert}}, ReleasedTools: []string{"make", "edit", "tell"},
					ReleasedCalls: map[string]ReleasedCall{"edit": {Each: "add", OrEach: "replace"}, "tell": {Expressions: map[string]string{"label": "(SELECT id FROM others WHERE name = {who})"}}}},
				{ID: "things.update", Forms: []WriteFormSpec{{Kind: WriteFormUpdate}}, ReleasedTools: []string{"halt", "edit"},
					ReleasedCalls: map[string]ReleasedCall{
						"halt": {Set: map[string]string{"state": "off"}, Columns: map[string]string{"note": "reason"}, Where: map[string]string{"id": "thing"}},
						"edit": {Each: "change", Prefix: "n", Where: map[string]string{"id": "id"}},
					}},
				{ID: "things.delete", Forms: []WriteFormSpec{{Kind: WriteFormDelete}}, ReleasedTools: []string{"edit"},
					ReleasedCalls: map[string]ReleasedCall{"edit": {Each: "remove", Clear: "replace", Where: map[string]string{"id": "remove"}}}},
			},
		},
	}}
}

func TestACallOfAReleasedToolBecomesItsRows(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		sql        string
		unplaced   []string
	}{
		{"values keep their text", "make", map[string]any{"label": "it's $HOME", "detail": map[string]any{"ok": true, "n": float64(3), "l": []any{"a'b"}}},
			"INSERT INTO things(label, detail)\nVALUES ('it''s $HOME',\n  json_object('l', json_array('a''b'), 'n', 3, 'ok', json('true')));", nil},
		{"an argument without a column is named", "make", map[string]any{"label": "a", "color": "red", "size": nil},
			"INSERT INTO things(label)\nVALUES ('a');", []string{"color"}},
		{"a set value, a renamed argument and a row", "halt", map[string]any{"thing": "t1", "reason": "done"},
			"UPDATE things SET state = 'off', note = 'done'\nWHERE id = 't1';", nil},
		{"no row to act on", "halt", map[string]any{"reason": "done"}, "", nil},
		{"one call, several rows", "edit", map[string]any{
			"add":    []any{map[string]any{"label": "a"}},
			"change": []any{map[string]any{"id": "t1", "state": "on"}, map[string]any{"id": "t2", "mood": "x", "label": "b"}},
			"remove": []any{"t3"},
		}, "BEGIN;\nINSERT INTO things(label)\nVALUES ('a');\nUPDATE things SET state = 'on'\nWHERE id = 't1';\nUPDATE things SET label = 'b'\nWHERE id = 't2';\nDELETE FROM things\nWHERE id = 't3';\nCOMMIT;", []string{"change"}},
		{"new rows take the place of all", "edit", map[string]any{"replace": []any{map[string]any{"label": "a"}}},
			"BEGIN;\nDELETE FROM things;\nINSERT INTO things(label)\nVALUES ('a');\nCOMMIT;", nil},
		{"a number behind its prefix", "edit", map[string]any{"change": []any{map[string]any{"id": "n12", "state": "on"}}},
			"UPDATE things SET state = 'on'\nWHERE id = 12;", nil},
		{"a value that is looked up", "tell", map[string]any{"who": "a'b", "note": "yes"},
			"INSERT INTO things(label, note)\nVALUES ((SELECT id FROM others WHERE name = 'a''b'),\n  'yes');", nil},
		{"a lookup without its argument", "tell", map[string]any{"note": "yes"}, "", nil},
		{"another tool", "other", map[string]any{"label": "a"}, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := statementForCall(releasedCallRelations(), tc.tool, tc.args)
			if ok != (tc.sql != "") || got.SQL != tc.sql || !slices.Equal(got.Unplaced, tc.unplaced) {
				t.Errorf("got %v\n%s\nwithout %v", ok, got.SQL, got.Unplaced)
			}
		})
	}
}

func TestAHeredocEndsOnlyAtItsOwnWord(t *testing.T) {
	if got, want := SQLiteCommand("db", "SELECT '\nSQL\nSQL_\n';"), "sqlite3 db <<'SQL__'\nSELECT '\nSQL\nSQL_\n';\nSQL__"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
