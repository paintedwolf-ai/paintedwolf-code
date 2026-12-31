package portablepython

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
)

func TestTempOriginsRecordsChangesImmediatelyInOrder(t *testing.T) {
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
		ctx:    context.Background(),
		dir:    realDir,
		record: func(changes ...evidence.FileChange) { recorded = append(recorded, changes...) },
	}
	o.Changed("old/out.txt", true)
	o.Moved("old", "renamed", true)

	if len(recorded) != 2 {
		t.Fatalf("recorded %d changes, want 2: %+v", len(recorded), recorded)
	}
	if recorded[0].Kind != evidence.FileWritten || recorded[0].Path != filepath.Join(realDir, "old", "out.txt") || !recorded[0].Program {
		t.Fatalf("unexpected first change: %+v", recorded[0])
	}
	if recorded[1].Kind != evidence.FileMoved || recorded[1].Path != filepath.Join(realDir, "renamed") || !recorded[1].Folder {
		t.Fatalf("unexpected second change: %+v", recorded[1])
	}
}

func TestTempOriginsMovedToSamePathIsNoOp(t *testing.T) {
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
		ctx:    context.Background(),
		dir:    realDir,
		record: func(changes ...evidence.FileChange) { recorded = append(recorded, changes...) },
	}
	o.Changed("out.txt", true)
	o.Moved("out.txt", "out.txt", false)

	wantPath := filepath.Join(realDir, "out.txt")
	if len(recorded) != 1 || recorded[0].Kind != evidence.FileWritten || recorded[0].Path != wantPath || !recorded[0].Program {
		t.Fatalf("recorded %+v after same-name move, want single FileWritten for %q", recorded, wantPath)
	}
}
