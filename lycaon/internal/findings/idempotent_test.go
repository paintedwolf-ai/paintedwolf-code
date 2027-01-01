package findings_test

import (
	"context"
	"testing"
)

func TestAppendIsIdempotent(t *testing.T) {
	const session = "root-1"
	store := newFindingsStore(t, session)
	if !appendFinding(t, store, session, "job-a", "same note", "pkg/foo.go") {
		t.Fatal("first append should insert")
	}
	if appendFinding(t, store, session, "job-a", "same note", "pkg/foo.go") {
		t.Fatal("duplicate append should be idempotent")
	}
	if appendFinding(t, store, session, "job-a", "  same note  ", "pkg/foo.go") {
		t.Fatal("whitespace-normalized duplicate should be idempotent")
	}
	if !appendFinding(t, store, session, "job-a", "other note", "pkg/foo.go") {
		t.Fatal("different summary should insert")
	}
	if !appendFinding(t, store, session, "job-b", "same note", "pkg/foo.go") {
		t.Fatal("different agent should insert")
	}
	got, err := store.List(context.Background(), session, 10)
	if err != nil {
		t.Fatalf("list findings: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("list = %d want 3 distinct findings", len(got))
	}
}
