package schema

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

// Compare provider validation to actual stock SQLite, including inherited
// uniqueness and NULL behavior on a secondary constraint.
func TestProviderConstraintParity(t *testing.T) {
	ctx := context.Background()
	db, c, err := sqlconn.Open(ctx, &sqlite.Driver{}, ":memory:")
	if err != nil {
		t.Fatalf("open reference: %v", err)
	}
	defer db.Close()
	defer c.Close()
	if _, err = c.ExecContext(ctx, Reference()); err != nil {
		t.Fatalf("install reference: %v", err)
	}
	objects, err := Objects()
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	names := map[string]Object{}
	for _, o := range objects {
		names[o.Name] = o
	}
	if !reflect.DeepEqual(names["calls"].Columns, names["base_calls"].Columns) {
		t.Fatal("base columns diverged")
	}
	call := []any{"a", "b", "p", int64(1), nil, "site", "a", "b", int64(1), "unknown", "go"}
	missing := append([]any(nil), call...)
	missing[5] = nil
	for _, test := range []struct {
		table string
		rows  [][]any
		valid bool
	}{
		{"base_calls", [][]any{call}, true},
		{"base_calls", [][]any{call, call}, false},
		{"base_calls", [][]any{missing}, false},
		{"capabilities", [][]any{{"go", "calls", "method", "unsupported", nil}}, false},
		{"capabilities", [][]any{{"go", "calls", "method", "partial", nil}}, true},
		{"definition_pairs", [][]any{{"x", nil, "removed"}, {"y", nil, "removed"}}, true},
		{"definition_pairs", [][]any{{"x", "a", "same"}, {"y", "a", "same"}}, false},
		{"coverage", [][]any{{"x", "calls", int64(2), int64(1), nil}}, false},
	} {
		if _, err := c.ExecContext(ctx, "DELETE FROM "+test.table); err != nil {
			t.Fatalf("reset %s: %v", test.table, err)
		}
		var insertErr error
		for _, row := range test.rows {
			_, insertErr = c.ExecContext(ctx, "INSERT INTO "+test.table+" VALUES(?"+strings.Repeat(",?", len(row)-1)+")", row...)
			if insertErr != nil {
				break
			}
		}
		err := names[test.table].Validate(ctx, test.rows)
		if (insertErr == nil) != test.valid || (err == nil) != test.valid {
			t.Errorf("%s expected valid=%t SQLite=%v validator=%v", test.table, test.valid, insertErr, err)
		}
	}
}

// texts returns two values a text column accepts.
func texts(c Column) (string, string) {
	if c.domain == nil {
		return "a", "b"
	}
	var allowed []string
	for v := range c.domain {
		allowed = append(allowed, v.(string))
	}
	slices.Sort(allowed)
	return allowed[0], allowed[1]
}

// Exercise every graph column, including a conflict in one key while the
// remaining columns differ. SQLite itself resolves constraints for the oracle.
func TestAllProviderConstraints(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, &sqlite.Driver{}, ":memory:")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer c.Close()
	if _, err := c.ExecContext(ctx, Reference()); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	objects, err := Objects()
	testutil.FailErr(t, "objects", err)
	checks, columns := 0, 0
	for _, o := range objects {
		if o.Kind != Graph {
			continue
		}
		base := make([]any, len(o.Columns))
		alt := make([]any, len(o.Columns))
		for i, col := range o.Columns {
			switch col.Type {
			case "TEXT":
				base[i], alt[i] = texts(col)
			case "INTEGER":
				base[i], alt[i] = int64(1), int64(0)
			default:
				t.Fatalf("no specimen for %s", col.Type)
			}
		}
		check := func(probe string, rows ...[]any) {
			t.Helper()
			if _, err := c.ExecContext(ctx, "DELETE FROM "+o.Name); err != nil {
				testutil.FailErr(t, "exec context", err)
			}
			var stock error
			for _, row := range rows {
				_, stock = c.ExecContext(ctx, "INSERT INTO "+o.Name+" VALUES(?"+strings.Repeat(",?", len(row)-1)+")", row...)
				if stock != nil {
					break
				}
			}
			result := o.Validate(ctx, rows)
			if (stock == nil) != (result == nil) || probe == "base" && stock != nil {
				t.Errorf("%s %s stock=%v validate=%v", o.Name, probe, stock, result)
			}
			checks++
		}
		check("base", base)
		check("duplicates", base, base)
		for i, col := range o.Columns {
			columns++
			for _, value := range []any{nil, base[i]} {
				row := append([]any(nil), alt...)
				row[i] = value
				check(col.Name, base, row)
			}
			invalid := append([]any(nil), base...)
			if col.Type == "TEXT" {
				invalid[i] = "outside"
			} else {
				invalid[i] = int64(-21)
			}
			check(col.Name, invalid)
			row := append([]any(nil), base...)
			row[i] = alt[i]
			check(col.Name, base, row)
		}
	}
	t.Logf("provider columns=%d SQL mutation probes=%d", columns, checks)
}
