package project_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
)

func TestHostDataDirLayout(t *testing.T) {
	base := t.TempDir()
	got := project.HostDataDir(base, "proj-1")
	want := filepath.Join(base, "projects", "proj-1")
	if got != want {
		t.Fatalf("HostDataDir = %q want %q", got, want)
	}
	if project.HostDataDir(base, "") != "" {
		t.Fatal("empty project id should yield empty dir")
	}
}
