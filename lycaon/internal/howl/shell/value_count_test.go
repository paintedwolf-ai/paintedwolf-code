package shell

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestARowWithTheWrongNumberOfValuesIsCounted(t *testing.T) {
	b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	_, _, err := runSQL(t, b, nil, "seed", "root.db", "CREATE TABLE notes(a, b, c); CREATE TABLE pairs(a, b)")
	testutil.FailErr(t, "seed", err)
	for sql, want := range map[string]ValueCountError{
		"INSERT INTO notes(a, b, c) VALUES (1, 2)":                              {3, 2},
		"INSERT INTO main.notes(a, b) VALUES (1, 2), (3, max(4, 5), 6)":         {2, 3},
		"INSERT OR IGNORE INTO notes(a, b) VALUES ('x, y')":                     {2, 1},
		"REPLACE INTO notes(a) VALUES ((SELECT 1), 2) RETURNING a":              {1, 2},
		"INSERT INTO notes(a, b, c) SELECT a, (SELECT b FROM pairs) FROM pairs": {3, 2},
		"INSERT INTO notes(a, b, c) SELECT DISTINCT * FROM pairs":               {},
		"INSERT INTO notes(a, b) VALUES (1, missing)":                           {},
		"INSERT INTO missing VALUES (1, 2)":                                     {},
		"INSERT INTO missing(a, b) VALUES (1)":                                  {},
		"INSERT INTO notes(a, missing) VALUES (1)":                              {},
	} {
		_, _, err := runSQL(t, b, nil, "count", "root.db", sql)
		got, counted := RowCounts(err)
		if want == (ValueCountError{}) {
			if counted || Kind(err) != UnknownObject {
				t.Errorf("%s: %q %v, want it reported without counts", sql, Kind(err), got)
			}
			continue
		}
		if Kind(err) != ValueCount || !counted || *got != want {
			t.Errorf("%s: %q %v, want %v", sql, Kind(err), got, want)
		}
	}
}
