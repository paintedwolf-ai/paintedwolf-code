package sourcecatalog

import (
	"bytes"
	"github.com/lycaon/lycaon/internal/testutil"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func literalCandidatePaths(entries []Entry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths
}

func writeLiteralFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	testutil.FailErr(t, "create fixture directory", os.MkdirAll(filepath.Dir(abs), 0o700))
	testutil.FailErr(t, "write fixture", os.WriteFile(abs, []byte(content), 0o600))
	noteLiteralFixtureWrite(abs)
	t.Cleanup(func() {
		literalFixtureVersions.Lock()
		delete(literalFixtureVersions.paths, abs)
		literalFixtureVersions.Unlock()
	})
}

func literalTestOpener(root string) func(Entry) (io.ReadCloser, error) {
	return func(entry Entry) (io.ReadCloser, error) {
		return os.Open(filepath.Join(root, filepath.FromSlash(entry.Path)))
	}
}

func BenchmarkContentLearning(b *testing.B) {
	for _, source := range []struct {
		name  string
		bytes []byte
	}{
		{"ascii", bytes.Repeat([]byte("package main\nfunc lookup(value string) bool { return value == \"token\" }\n"), 1024)},
		{"unicode", bytes.Repeat([]byte("package main // Kelvin Σigma İstanbul élan\n"), 1024)},
	} {
		b.Run(source.name, func(b *testing.B) {
			b.SetBytes(int64(len(source.bytes)))
			b.ReportAllocs()
			for b.Loop() {
				content := newLiteralContent(int64(len(source.bytes)))
				if _, err := content.Write(source.bytes); err != nil {
					b.Fatalf("construct content filter: %v", err)
				}
				if _, err := content.finish(); err != nil {
					b.Fatalf("construct content filter: %v", err)
				}
			}
		})
	}
}
