package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestSyncOARFactKeysMatchesCommittedAndDetectsStaleness(t *testing.T) {
	t.Parallel()
	root, _, err := resolvePaths(filepath.Clean(filepath.Join("..", "..")))
	if err != nil {
		t.Fatalf("resolve module: %v", err)
	}
	tmp := copyOARProfileToTempRoot(t, root)
	rel := filepath.Join("internal", "oar", "fact_keys.generated.go")
	path := filepath.Join(tmp, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create output directory: %v", err)
	}
	if err := syncOARFactKeys(tmp, false); err != nil {
		t.Fatalf("project the bundled profile: %v", err)
	}
	generated, err := os.ReadFile(path) // #nosec G304 -- temporary output
	if err != nil || len(generated) == 0 {
		t.Fatalf("read nonempty projection: %v", err)
	}
	committed, err := os.ReadFile(filepath.Join(root, rel)) // #nosec G304 -- module output
	if err != nil || !bytes.Equal(generated, committed) {
		t.Fatalf("committed keys diverge from bundled profile: %v", err)
	}
	assertUnchanged := func(want []byte) {
		t.Helper()
		got, err := os.ReadFile(path) // #nosec G304 -- temporary output
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("check-only projection altered the %d-byte artifact: %v", len(want), err)
		}
	}
	if err := syncOARFactKeys(tmp, true); err != nil {
		t.Fatalf("check fresh projection: %v", err)
	}
	assertUnchanged(generated)
	truncated := generated[:len(generated)/2]
	if err := os.WriteFile(path, truncated, 0o600); err != nil {
		t.Fatalf("truncate projection: %v", err)
	}
	if err := syncOARFactKeys(tmp, true); err == nil {
		t.Fatal("accepted truncated fact keys")
	}
	assertUnchanged(truncated)
}
