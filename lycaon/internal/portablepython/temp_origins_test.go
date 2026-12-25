package portablepython

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
)

func TestTempOriginsMovedDirectoryRewritesWrittenFiles(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(realDir, "old"), 0o700); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "old", "out.txt"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write out.txt: %v", err)
	}

	var recorded []evidence.FileChange
	o := &tempOrigins{
		ctx:     context.Background(),
		dir:     realDir,
		record:  func(changes ...evidence.FileChange) { recorded = append(recorded, changes...) },
		written: map[string]evidence.FileChangeKind{},
	}
	o.Opened("old/out.txt", false, true, true)
	o.Moved("old", "renamed", true)
	o.end()

	wantPath := filepath.Join(realDir, "renamed", "out.txt")
	if len(recorded) != 2 {
		t.Fatalf("recorded %d changes, want 2: %+v", len(recorded), recorded)
	}
	if recorded[0].Kind != evidence.FileMoved || recorded[0].Path != filepath.Join(realDir, "renamed") || !recorded[0].Folder {
		t.Fatalf("unexpected move change: %+v", recorded[0])
	}
	if recorded[1].Kind != evidence.FileWritten || recorded[1].Path != wantPath || !recorded[1].Program {
		t.Fatalf("unexpected written change after directory move: %+v, want path %q", recorded[1], wantPath)
	}
}

func TestCutTempPathPrefixHandlesSlashAndBackslash(t *testing.T) {
	cases := []struct {
		path, from string
		wantRel    string
		wantOK     bool
	}{
		{"/tmp/old/sub/a.txt", "/tmp/old", "sub/a.txt", true},
		{"/tmp/old", "/tmp/old", "", true},
		{"/tmp/older/a.txt", "/tmp/old", "", false},
		{`C:\tmp\old\sub\a.txt`, `C:\tmp\old`, "sub/a.txt", true},
		{`C:\tmp\old`, `C:\tmp\old`, "", true},
		{`C:\tmp\older\a.txt`, `C:\tmp\old`, "", false},
	}
	for _, tc := range cases {
		rel, ok := cutTempPathPrefix(tc.path, tc.from)
		if rel != tc.wantRel || ok != tc.wantOK {
			t.Errorf("cutTempPathPrefix(%q, %q) = (%q, %v), want (%q, %v)", tc.path, tc.from, rel, ok, tc.wantRel, tc.wantOK)
		}
	}
}

func TestTempOriginsMovedToSamePathKeepsWrittenFile(t *testing.T) {
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "out.txt"), []byte("data"), 0o600); err != nil {
		t.Fatalf("write out.txt: %v", err)
	}
	var recorded []evidence.FileChange
	o := &tempOrigins{
		ctx:     context.Background(),
		dir:     realDir,
		record:  func(changes ...evidence.FileChange) { recorded = append(recorded, changes...) },
		written: map[string]evidence.FileChangeKind{},
	}
	o.Opened("out.txt", false, true, true)
	o.Moved("out.txt", "out.txt", false)
	o.end()

	wantPath := filepath.Join(realDir, "out.txt")
	if len(recorded) != 1 || recorded[0].Kind != evidence.FileWritten || recorded[0].Path != wantPath || !recorded[0].Program {
		t.Fatalf("recorded %+v after same-name move, want single FileWritten for %q", recorded, wantPath)
	}
}
