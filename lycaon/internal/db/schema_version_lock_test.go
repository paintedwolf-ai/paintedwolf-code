package db

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReleaseSchemaLockMatchesHost(t *testing.T) {
	raw, err := os.ReadFile("schema_version_lock.json")
	testutil.FailErr(t, "read release schema lock", err)
	var lock struct {
		Version int `json:"schema_version"`
	}
	testutil.FailErr(t, "decode release schema lock", json.Unmarshal(raw, &lock))
	if lock.Version != SchemaVersion {
		t.Fatalf("release schema lock = %d, host schema = %d", lock.Version, SchemaVersion)
	}
}

func publishedBaseline(t *testing.T, revision int) migrations.Baseline {
	t.Helper()
	published, err := PublishedBaselines()
	testutil.FailErr(t, "decode published schemas", err)
	for _, entry := range published {
		if entry.Revision == revision {
			return entry.Baseline
		}
	}
	t.Fatalf("schema revision %d is not published", revision)
	return migrations.Baseline{}
}

// The current schema matches its recorded identity: the published shape when a
// published build holds SchemaVersion, otherwise the candidate fixture. Only one
// revision past the newest published one exists.
func TestSchemaShapeMatchesItsRecordedIdentity(t *testing.T) {
	const rule = "docs/compatibility.md#schema-changes"
	published, err := PublishedBaselines()
	testutil.FailErr(t, "decode published schemas", err)
	current, err := CurrentBaseline(t.Context())
	testutil.FailErr(t, "read current schema", err)
	newest := 0
	for _, entry := range published {
		newest = max(newest, entry.Revision)
		if entry.Revision == SchemaVersion && entry.Baseline != current {
			t.Fatalf("schema.sql has shape %s, but a published build holds revision %d with shape %s; advance SchemaVersion and add an adjacent step (%s)", current.Shape, SchemaVersion, entry.Shape, rule)
		}
	}
	if SchemaVersion > newest+1 {
		t.Fatalf("schema revision %d is more than one step past published revision %d; join the unpublished revision's step instead (%s)", SchemaVersion, newest, rule)
	}
	if SchemaVersion == newest {
		return
	}
	reseed := "rm -rf lycaon/testdata/upgrade-corpus/candidate && ./task upgrade:corpus:seed"
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "candidate", "MANIFEST.json"))
	if err != nil {
		t.Fatalf("revision %d is unpublished and has no candidate fixture; seed it with %s (%s): %v", SchemaVersion, reseed, rule, err)
	}
	var manifest struct {
		SchemaIdentity migrations.Baseline `json:"schema_identity"`
	}
	testutil.FailErr(t, "decode candidate fixture manifest", json.Unmarshal(raw, &manifest))
	if manifest.SchemaIdentity != current {
		t.Fatalf("schema.sql has shape %s at unpublished revision %d, but the candidate fixture holds revision %d shape %s; edit the current step to match and re-seed the candidate fixture with %s (%s)", current.Shape, SchemaVersion, manifest.SchemaIdentity.Revision, manifest.SchemaIdentity.Shape, reseed, rule)
	}
}
