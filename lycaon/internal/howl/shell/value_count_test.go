package shell

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type stubSecretText struct{ secret string }

func (s stubSecretText) Holds(text string) bool { return strings.Contains(text, s.secret) }
func (s stubSecretText) Shown(text string) string {
	return strings.ReplaceAll(text, s.secret, "[secret]")
}
func (s stubSecretText) Stored(text string) (string, bool) { return text, true }

func TestARowWithTheWrongNumberOfValuesIsCounted(t *testing.T) {
	b := newCopyFixtureBroker(t, "root-A", "rec-actor-1", copyTestReaders())
	_, _, err := runSQL(t, b, nil, "seed", "root.db", "CREATE TABLE notes(a, b, c); CREATE TABLE pairs(a, b)")
	testutil.FailErr(t, "seed", err)
	for sql, want := range map[string]ValueCountError{
		"INSERT INTO notes(a, b, c) VALUES (1, 2)": {
			Columns: 3, Values: 2, Row: 1,
			Pairs: "Row 1: a = 1; b = 2; c = (missing)",
		},
		"INSERT INTO main.notes(a, b) VALUES (1, 2), (3, max(4, 5), 6)": {
			Columns: 2, Values: 3, Row: 2,
			Pairs: "Row 2: a = 3; b = max(4, 5); (extra) = 6",
		},
		"INSERT OR IGNORE INTO notes(a, b) VALUES ('x, y')": {
			Columns: 2, Values: 1, Row: 1,
			Pairs: "Row 1: a = 'x, y'; b = (missing)",
		},
		"REPLACE INTO notes(a) VALUES ((SELECT 1), 2) RETURNING a": {
			Columns: 1, Values: 2, Row: 1,
			Pairs: "Row 1: a = (SELECT 1); (extra) = 2",
		},
		"INSERT INTO notes(a, b, c) SELECT a, (SELECT b FROM pairs) FROM pairs": {
			Columns: 3, Values: 2, FromSelect: true,
		},
		"INSERT INTO notes(a, b, c) SELECT DISTINCT * FROM pairs": {},
		"INSERT INTO notes(a, b) VALUES (1, missing)":             {},
		"INSERT INTO missing VALUES (1, 2)":                       {},
		"INSERT INTO notes VALUES (1, 2)":                         {},
		"INSERT INTO missing(a, b) VALUES (1)":                    {},
		"INSERT INTO notes(a, missing) VALUES (1)":                {},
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
			t.Errorf("%s: %q %+v, want %+v", sql, Kind(err), got, want)
		}
	}
}

func TestMiscountedValuePairsTruncateAndRedactSecrets(t *testing.T) {
	longVal := "'" + strings.Repeat("abcdefghij", 8) + "'"
	tokens := []string{
		"INSERT", "INTO", "deliveries", "(", "summary", ",", "findings", ",", "coverage_gaps", ")",
		"VALUES", "(", longVal, ",", "'token-secret-xyz'", ")",
	}
	got, _ := miscounted(tokens, stubSecretText{secret: "token-secret-xyz"}.Shown)
	if got == nil || got.Columns != 3 || got.Values != 2 || got.Row != 1 {
		t.Fatalf("miscounted = %+v, want 3 cols / 2 vals / row 1", got)
	}
	if strings.Contains(got.Pairs, "token-secret-xyz") {
		t.Fatalf("Pairs leaked secret: %q", got.Pairs)
	}
	if !strings.Contains(got.Pairs, "[secret]") || !strings.Contains(got.Pairs, "…") || !strings.Contains(got.Pairs, "coverage_gaps = (missing)") {
		t.Fatalf("Pairs = %q, want redacted secret, truncated long value, and missing column", got.Pairs)
	}
}

func TestMiscountedValuePairsRedactSecretsWithDoubleSpacesAndNewlines(t *testing.T) {
	secret := "line1  two-spaces\nline2"
	tokens := []string{
		"INSERT", "INTO", "deliveries", "(", "summary", ",", "findings", ",", "coverage_gaps", ")",
		"VALUES", "(", "'" + secret + "'", ",", "'ok'", ")",
	}
	got, _ := miscounted(tokens, stubSecretText{secret: secret}.Shown)
	if got == nil {
		t.Fatal("miscounted returned nil")
	}
	if strings.Contains(got.Pairs, "line1") || strings.Contains(got.Pairs, "line2") {
		t.Fatalf("Pairs leaked multi-space/newline secret: %q", got.Pairs)
	}
	if !strings.Contains(got.Pairs, "[secret]") {
		t.Fatalf("Pairs = %q, want masked secret", got.Pairs)
	}
}
