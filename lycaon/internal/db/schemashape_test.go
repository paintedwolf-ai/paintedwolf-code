package db

import (
	"strings"
	"testing"
)

func TestSchemaShapeDiffsEachVirtualTableIndependently(t *testing.T) {
	t.Parallel()

	first := "CREATE VIRTUAL TABLE messages_fts USING fts5 ( content )"
	second := "CREATE VIRTUAL TABLE evidence_fts USING fts5 ( path )"
	if got := objectNameFromSQL(first); got != "messages_fts" {
		t.Fatalf("objectNameFromSQL(%q) = %q, want messages_fts", first, got)
	}
	if got := objectNameFromSQL(second); got != "evidence_fts" {
		t.Fatalf("objectNameFromSQL(%q) = %q, want evidence_fts", second, got)
	}

	want := Shape{
		Tables: []string{
			first,
			second,
		},
	}
	got := Shape{
		Tables: []string{
			"CREATE VIRTUAL TABLE messages_fts USING fts5 ( content , tokenize = 'unicode61' )",
			second,
		},
	}

	diffs := want.Diff(got)
	if len(diffs) == 0 {
		t.Fatal("Diff hid a difference in the first virtual table")
	}
	if !strings.Contains(diffs[0], "messages_fts") {
		t.Fatalf("Diff reported %v, want diff naming messages_fts", diffs)
	}
}
