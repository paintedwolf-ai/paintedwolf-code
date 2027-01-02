package sourcecatalog

import (
	"bytes"
	"context"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

var literalFixtureVersions struct {
	sync.Mutex
	sequence uint64
	paths    map[string]uint64
}

func noteLiteralFixtureWrite(path string) {
	literalFixtureVersions.Lock()
	defer literalFixtureVersions.Unlock()
	if literalFixtureVersions.paths == nil {
		literalFixtureVersions.paths = map[string]uint64{}
	}
	literalFixtureVersions.sequence++
	literalFixtureVersions.paths[path] = literalFixtureVersions.sequence
}

// fixtureFileVersion supplies explicit change facts when the platform lacks them.
func fixtureFileVersion(root string, entry Entry) fspath.FileObservation {
	version := fileVersion(root, entry)
	if version.Known {
		return version
	}
	path := filepath.Join(root, filepath.FromSlash(entry.Path))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fspath.FileObservation{}
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	literalFixtureVersions.Lock()
	sequence := literalFixtureVersions.paths[path]
	literalFixtureVersions.Unlock()
	return fspath.FileObservation{Known: true, Links: 1, Size: info.Size(), Identity: fspath.AllocationIdentity{Device: 1, Inode: h.Sum64()}, Changed: int64(sequence) ^ info.ModTime().UnixNano() ^ int64(info.Mode())}
}

func captureObserved(read *ContentRead, ctx context.Context, content []byte) bool {
	defer read.Close()
	_, err := io.Copy(io.Discard, read.Wrap(ctx, bytes.NewReader(content)))
	return err == nil && read.Commit()
}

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
