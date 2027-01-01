package admit

import (
	"database/sql"
	"slices"
	"testing"
)

// Each part of an INSERT with a RETURNING list gets the arguments that SQLite
// gives its parameters in the whole statement.
func TestAnInsertAndItsListGetTheirOwnArguments(t *testing.T) {
	y := sql.Named("y", "named")
	for _, c := range []struct {
		insert, list []string
		all          []any
		into, listed []any
	}{
		{insert: []string{"?", "?"}, list: []string{"?"}, all: []any{"a", "b", "c"}, into: []any{"a", "b"}, listed: []any{"c"}},
		{insert: []string{"1"}, list: []string{"?"}, all: []any{"a"}, into: []any{}, listed: []any{"a"}},
		{insert: []string{":y"}, list: []string{"?", ":y", "?"}, all: []any{y, "a", "b"}, into: []any{y}, listed: []any{"a", y, "b"}},
	} {
		tokens := slices.Concat([]string{"INSERT", "INTO", "t", "VALUES", "("}, c.insert, []string{")", "RETURNING"}, c.list)
		got, ok := SplitReturning(tokens)
		if !ok {
			t.Fatalf("%v has no list", tokens)
		}
		into, listed := got.Arguments(c.all)
		if !slices.Equal(into, c.into) || !slices.Equal(listed, c.listed) {
			t.Errorf("%v: the insert gets %v, the list %v", tokens, into, listed)
		}
	}
}
