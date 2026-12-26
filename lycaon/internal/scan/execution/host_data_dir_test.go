package execution

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostDataDirUsesProjectIDWhenKnown(t *testing.T) {
	ctx := context.Background()
	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(ctx, reg, t.TempDir())
	testutil.FailErr(t, "create project", err)
	rootPath := project.PrimaryRootPath(p)

	dataDir := t.TempDir()
	r := &Runner{
		DataDir: dataDir,
		Events:  &events.Publisher{Lookup: project.ScopeLookup{Registry: reg}},
	}

	got, err := r.hostDataDir(ctx, &api.CodeScan{ID: "scan-1", CanonicalPath: rootPath})
	testutil.FailErr(t, "find host data", err)
	want := project.HostDataDir(dataDir, p.ID)
	if got != want {
		t.Fatalf("host data dir = %q, want the project-keyed %q", got, want)
	}
	if strings.Contains(got, "path-") {
		t.Fatalf("scan evidence still keyed by path hash: %q", got)
	}
}

func TestHostDataDirFallsBackToPathKey(t *testing.T) {
	ctx := context.Background()
	reg := projecttest.NewRegistry(t)

	dataDir := t.TempDir()
	unowned := t.TempDir()
	r := &Runner{
		DataDir: dataDir,
		Events:  &events.Publisher{Lookup: project.ScopeLookup{Registry: reg}},
	}

	got, err := r.hostDataDir(ctx, &api.CodeScan{ID: "scan-1", CanonicalPath: unowned})
	testutil.FailErr(t, "find host data", err)
	want := project.PathKeyedHostDataDir(dataDir, unowned)
	if got != want {
		t.Fatalf("host data dir = %q, want the path-keyed fallback %q", got, want)
	}
	if filepath.Base(got) == "" || !strings.HasPrefix(filepath.Base(got), "path-") {
		t.Fatalf("expected a path- keyed directory, got %q", got)
	}
}

func TestHostDataDirWithoutPublisherStillResolves(t *testing.T) {
	dataDir := t.TempDir()
	workspace := t.TempDir()
	r := &Runner{DataDir: dataDir}

	got, err := r.hostDataDir(context.Background(), &api.CodeScan{ID: "scan-1", CanonicalPath: workspace})
	testutil.FailErr(t, "find host data", err)
	if got != project.PathKeyedHostDataDir(dataDir, workspace) {
		t.Fatalf("host data dir = %q, want the path-keyed fallback", got)
	}
}

type failingLookup struct{ err error }

func (l failingLookup) ResolveProject(context.Context, string) (string, string, bool, error) {
	return "", "", false, l.err
}

// Evidence of a project's scan never lands beside the project because its
// project could not be read.
func TestHostDataDirNeedsAKnownProject(t *testing.T) {
	want := errors.New("projects unavailable")
	r := &Runner{DataDir: t.TempDir(), Events: &events.Publisher{Lookup: failingLookup{want}}}
	if dir, err := r.hostDataDir(t.Context(), &api.CodeScan{ID: "scan-1", CanonicalPath: t.TempDir()}); !errors.Is(err, want) || dir != "" {
		t.Fatalf("host data dir = %q, %v, want %v", dir, err, want)
	}
}
