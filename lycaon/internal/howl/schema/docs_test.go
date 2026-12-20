package schema

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGeneratedReference(t *testing.T) {
	doc, err := Markdown()
	testutil.FailErr(t, "markdown", err)
	if os.Getenv("UPDATE_WORKSPACE_SCHEMA") == "1" {
		testutil.FailErr(t, "update schema reference", os.WriteFile("README.md", []byte(doc), 0o600))
	}
	committed, err := os.ReadFile("README.md")
	if err != nil || string(committed) != doc {
		t.Fatalf("regenerate schema/README.md with UPDATE_WORKSPACE_SCHEMA=1: %v", err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(Reference())))
	if !strings.Contains(doc, fmt.Sprintf("v%d\n", relation.SchemaVersion)) || !strings.Contains(doc, digest) {
		t.Fatal("unversioned reference")
	}
	objects, err := Objects()
	testutil.FailErr(t, "objects", err)
	records, err := Records()
	testutil.FailErr(t, "records", err)
	objects = append(objects, records...)
	for _, o := range objects {
		section := "\n## " + o.Qualified() + "\n\n```sql\n" + o.SQL + ";\n```"
		if strings.Count(doc, "\n## "+o.Qualified()+"\n") != 1 || strings.Count(doc, section) != 1 {
			t.Errorf("missing or duplicate %s", o.Qualified())
		}
	}
	t.Logf("schema v%d DDL SHA256=%s objects=%d", Version, digest, len(objects))
}
