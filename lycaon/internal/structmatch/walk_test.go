package structmatch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCountMatchesMultiFile(t *testing.T) {
	dir := t.TempDir()
	writeWalkFile(t, dir, "a.go", "package a\n\nfunc f() { fmt.Println(\"x\") }\n")
	writeWalkFile(t, dir, "b.go", "package b\n\nfunc g() { fmt.Println(\"y\") }\n")
	writeWalkFile(t, dir, "c.txt", "fmt.Println(\"z\")\n")

	count, truncated, err := CountMatches(t.Context(), treeRequest(dir))
	testutil.FailErr(t, "CountMatches", err)
	if count != 2 || truncated {
		t.Fatalf("count = %d truncated = %v, want 2 complete", count, truncated)
	}
}

func TestCountMatchesDecodesSelfIdentifyingEncodings(t *testing.T) {
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		t.Run(encoding, func(t *testing.T) {
			dir := t.TempDir()
			raw := testutil.EncodeTextFixture(t, "package main\n\nfunc main() { fmt.Println(1) }\n", encoding)
			testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(dir, "main.go"), raw, 0o644))
			count, truncated, err := CountMatches(t.Context(), treeRequest(dir))
			testutil.FailErr(t, "CountMatches", err)
			if truncated || count != 1 {
				t.Fatalf("count = %d truncated = %v, want 1 complete", count, truncated)
			}
		})
	}
}

func TestCountMatchesMaxMatchesTruncated(t *testing.T) {
	dir := t.TempDir()
	src := "package main\n\nfunc main() {\n\tfmt.Println(\"a\")\n\tfmt.Println(\"b\")\n\tfmt.Println(\"c\")\n}\n"
	writeWalkFile(t, dir, "one.go", src)

	req := treeRequest(dir)
	req.MaxMatches = 2
	count, truncated, err := CountMatches(t.Context(), req)
	testutil.FailErr(t, "CountMatches", err)
	if count != 2 || !truncated {
		t.Fatalf("count = %d truncated = %v, want 2 truncated", count, truncated)
	}
}

func TestCountMatchesSkipsUnsupportedExtension(t *testing.T) {
	dir := t.TempDir()
	writeWalkFile(t, dir, "data.qzx9", "fmt.Println(\"x\")\n")
	writeWalkFile(t, dir, "ok.go", "package main\n\nfunc main() { fmt.Println(1) }\n")

	count, _, err := CountMatches(t.Context(), treeRequest(dir))
	testutil.FailErr(t, "CountMatches", err)
	if count != 1 {
		t.Fatalf("count = %d, want the match in ok.go", count)
	}
}

func TestCountMatchesSaysWhenAFileWasNotRead(t *testing.T) {
	dir := t.TempDir()
	writeWalkFile(t, dir, "ok.go", "package main\n\nfunc main() { fmt.Println(1) }\n")
	testutil.FailErr(t, "write undecodable source", os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package bad\x00\xff\xfe\x81"), 0o644))

	count, truncated, err := CountMatches(t.Context(), treeRequest(dir))
	testutil.FailErr(t, "CountMatches", err)
	if count != 1 || !truncated {
		t.Fatalf("count = %d truncated = %v, want the match in ok.go and an open count", count, truncated)
	}
}

func TestCountMatchesFilesCap(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		writeWalkFile(t, dir, fmt.Sprintf("f%d.go", i), "package p\n\nfunc f() { foo(1) }\n")
	}
	req := treeRequest(dir)
	req.Pattern, req.MaxFiles = `foo($A)`, 2
	count, truncated, err := CountMatches(t.Context(), req)
	testutil.FailErr(t, "CountMatches", err)
	if count != 2 || !truncated {
		t.Fatalf("count = %d truncated = %v, want 2 truncated", count, truncated)
	}
}

func treeRequest(root string) TreeRequest {
	return TreeRequest{Root: root, Pattern: `fmt.Println($A)`, MaxFiles: 100, MaxMatches: 100}
}

func writeWalkFile(t *testing.T, dir, name, content string) {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		testutil.FailErr(t, "write", err)
	}
}
