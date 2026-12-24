package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The reference explains every relation and every reason once, and follows a
// change to either source.
func TestReferenceFollowsItsSources(t *testing.T) {
	const vocab = "docs/openapi/vocab/UnresolvedCallReason.yaml"
	source, err := os.ReadFile(filepath.Join("..", "..", "..", vocab))
	testutil.FailErr(t, "read vocabulary", err)
	root := t.TempDir()
	out := filepath.Join(root, "lycaon", "internal", "howl", "schema", "README.md")
	for _, dir := range []string{filepath.Dir(filepath.Join(root, vocab)), filepath.Dir(out)} {
		testutil.FailErr(t, "create "+dir, os.MkdirAll(dir, 0o750))
	}
	testutil.FailErr(t, "write vocabulary", os.WriteFile(filepath.Join(root, vocab), source, 0o600))
	testutil.FailErr(t, "generate", run(root, false))
	testutil.FailErr(t, "check a fresh reference", run(root, true))
	doc, err := os.ReadFile(out)
	testutil.FailErr(t, "read reference", err)
	objects, err := schema.Objects()
	testutil.FailErr(t, "objects", err)
	records, err := schema.Records()
	testutil.FailErr(t, "records", err)
	for _, o := range append(objects, records...) {
		if strings.Count(string(doc), "\n## "+o.Qualified()+"\n") != 1 || !strings.Contains(string(doc), "\n## "+o.Qualified()+"\n\n```sql\n"+o.SQL+";\n```\n") {
			t.Errorf("missing or duplicate %s", o.Qualified())
		}
	}
	added := append(source, "  - id: another_reason\n    comment: means a value added later.\n"...)
	testutil.FailErr(t, "add a reason", os.WriteFile(filepath.Join(root, vocab), added, 0o600))
	if run(root, true) == nil {
		t.Error("a reference without the added reason passed the check")
	}
}
