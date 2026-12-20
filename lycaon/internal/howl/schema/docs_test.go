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

type refSection struct {
	Qualified string
	SQLBlocks []string
}

// parseReferenceSections parses level-2 headings and their fenced SQL blocks
// without depending on blank-line count or fence marker style.
func parseReferenceSections(doc string) ([]refSection, error) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	var sections []refSection
	var cur *refSection
	var inFence bool
	var fenceChar byte
	var fenceLen int
	var buf []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if inFence {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				sql := strings.TrimSuffix(strings.TrimSpace(strings.Join(buf, "\n")), ";")
				if cur != nil && strings.HasPrefix(strings.ToUpper(sql), "CREATE ") {
					cur.SQLBlocks = append(cur.SQLBlocks, sql)
				}
				inFence = false
				buf = nil
			} else {
				buf = append(buf, line)
			}
			continue
		}
		if ch, n, ok := openingFence(trimmed); ok {
			inFence = true
			fenceChar, fenceLen = ch, n
			buf = nil
			continue
		}
		if after, ok := strings.CutPrefix(trimmed, "## "); ok {
			sections = append(sections, refSection{Qualified: strings.TrimSpace(after)})
			cur = &sections[len(sections)-1]
		}
	}
	if inFence {
		return nil, fmt.Errorf("unclosed code fence")
	}
	return sections, nil
}

func openingFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

// verifyReferenceStructure checks doc against objects bidirectionally by
// qualified identity, retaining section and block multiplicities while
// permitting equal SQL under distinct qualified owners.
func verifyReferenceStructure(doc string, objects []Object) error {
	sections, err := parseReferenceSections(doc)
	if err != nil {
		return err
	}
	want := make(map[string]string, len(objects))
	for _, o := range objects {
		q := o.Qualified()
		if _, dup := want[q]; dup {
			return fmt.Errorf("duplicate schema object %s", q)
		}
		want[q] = strings.TrimSuffix(strings.TrimSpace(o.SQL), ";")
	}
	seen := make(map[string]int, len(sections))
	for _, sec := range sections {
		wantSQL, ok := want[sec.Qualified]
		if !ok {
			return fmt.Errorf("extra unrecognized object %s", sec.Qualified)
		}
		seen[sec.Qualified]++
		if seen[sec.Qualified] > 1 {
			return fmt.Errorf("duplicate section %s", sec.Qualified)
		}
		if len(sec.SQLBlocks) != 1 {
			return fmt.Errorf("section %s has %d SQL blocks, want 1", sec.Qualified, len(sec.SQLBlocks))
		}
		if sec.SQLBlocks[0] != wantSQL {
			return fmt.Errorf("misassociated definition for %s: got %q, want %q", sec.Qualified, sec.SQLBlocks[0], wantSQL)
		}
	}
	for _, o := range objects {
		q := o.Qualified()
		if seen[q] != 1 {
			return fmt.Errorf("omitted object %s", q)
		}
	}
	return nil
}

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
	testutil.FailErr(t, "verify reference structure", verifyReferenceStructure(doc, objects))
	t.Logf("schema v%d DDL SHA256=%s objects=%d", Version, digest, len(objects))
}

func TestGeneratedReferenceStructuralControls(t *testing.T) {
	doc, err := Markdown()
	testutil.FailErr(t, "markdown", err)
	objects, err := Objects()
	testutil.FailErr(t, "objects", err)
	records, err := Records()
	testutil.FailErr(t, "records", err)
	all := append(objects, records...)

	// Reformatting alone (extra blank lines, tilde fences) keeps the semantic check passing.
	reformatted := strings.ReplaceAll(doc, "```sql\n", "\n\n~~~\n")
	reformatted = strings.ReplaceAll(reformatted, "\n```", "\n~~~\n\n")
	testutil.FailErr(t, "reformatted reference", verifyReferenceStructure(reformatted, all))

	var covObj, diagObj Object
	for _, o := range all {
		switch o.Qualified() {
		case "records.coverage":
			covObj = o
		case "records.diagnostics":
			diagObj = o
		}
	}
	covBlock := "## records.coverage\n\n```sql\n" + covObj.SQL + ";\n```"

	cases := []struct {
		name string
		doc  string
	}{
		{
			name: "duplicate-section",
			doc:  doc + "\n\n" + covBlock + "\n",
		},
		{
			name: "second-sql-block-in-valid-section",
			doc:  strings.Replace(doc, covBlock, covBlock+"\n\n```sql\n"+covObj.SQL+";\n```", 1),
		},
		{
			name: "omitted-object",
			doc:  strings.Replace(doc, "\n\n"+covBlock, "", 1),
		},
		{
			name: "extra-unrecognized-object",
			doc:  doc + "\n\n## records.invented\n\n```sql\nCREATE TABLE invented(id TEXT);\n```\n",
		},
		{
			name: "misassociated-definition",
			doc:  strings.Replace(doc, covBlock, "## records.coverage\n\n```sql\n"+diagObj.SQL+";\n```", 1),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := verifyReferenceStructure(tc.doc, all); err == nil {
				t.Fatalf("control failed: %s unexpectedly passed structural verification", tc.name)
			}
		})
	}
}
