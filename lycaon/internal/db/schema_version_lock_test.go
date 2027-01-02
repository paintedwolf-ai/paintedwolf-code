package db

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSchemaVersionRecordAdmitsOnlyOnePositiveRevision(t *testing.T) {
	if got := mustSchemaVersion([]byte(`{"schema_version": 7}`)); got != 7 {
		t.Fatalf("schema version = %d, want 7", got)
	}
	for _, raw := range []string{
		`{"schema_version": 0}`,
		`{"schema_version": 5, "revision": 5}`,
		`{}`,
		`5`,
		`{"schema_version": 5} {"schema_version": 6}`,
		`{"schema_version": 5} trailing`,
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("schema version record %s accepted", raw)
				}
			}()
			mustSchemaVersion([]byte(raw))
		}()
	}
}

func releasedBaseline(t *testing.T, revision int) migrations.Baseline {
	t.Helper()
	released, err := ReleasedBaselines()
	testutil.FailErr(t, "decode released schemas", err)
	for _, entry := range released {
		if entry.Revision == revision {
			return entry.Baseline
		}
	}
	t.Fatalf("schema revision %d is not released", revision)
	return migrations.Baseline{}
}

// The current schema matches its recorded identity: the released shape when a
// released build holds SchemaVersion, otherwise the candidate fixture. Only one
// revision past the newest released one exists.
func TestSchemaShapeMatchesItsRecordedIdentity(t *testing.T) {
	const rule = "docs/compatibility.md#schema-changes"
	released, err := ReleasedBaselines()
	testutil.FailErr(t, "decode released schemas", err)
	current, err := CurrentBaseline(t.Context())
	testutil.FailErr(t, "read current schema", err)
	newest := 0
	for _, entry := range released {
		newest = max(newest, entry.Revision)
		if entry.Revision == SchemaVersion && entry.Baseline != current {
			t.Fatalf("schema.sql has shape %s, but a released build holds revision %d with shape %s; advance SchemaVersion and add an adjacent step (%s)", current.Shape, SchemaVersion, entry.Shape, rule)
		}
	}
	if SchemaVersion > newest+1 {
		t.Fatalf("schema revision %d is more than one step past released revision %d; join the unreleased revision's step instead (%s)", SchemaVersion, newest, rule)
	}
	if SchemaVersion == newest {
		return
	}
	reseed := "rm -rf lycaon/testdata/upgrade-corpus/candidate && ./task upgrade:corpus:seed"
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "candidate", "MANIFEST.json"))
	if err != nil {
		t.Fatalf("revision %d is unreleased and has no candidate fixture; seed it with %s (%s): %v", SchemaVersion, reseed, rule, err)
	}
	var manifest struct {
		SchemaIdentity migrations.Baseline `json:"schema_identity"`
	}
	testutil.FailErr(t, "decode candidate fixture manifest", json.Unmarshal(raw, &manifest))
	if manifest.SchemaIdentity != current {
		t.Fatalf("schema.sql has shape %s at unreleased revision %d, but the candidate fixture holds revision %d shape %s; edit the current step to match and re-seed the candidate fixture with %s (%s)", current.Shape, SchemaVersion, manifest.SchemaIdentity.Revision, manifest.SchemaIdentity.Shape, reseed, rule)
	}
}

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
