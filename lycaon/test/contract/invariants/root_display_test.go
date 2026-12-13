package invariants_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestAttachedRootDisplayResolvesToItsSource(t *testing.T) {
	roots := []projectroot.RootRef{
		{ID: "first", Label: "one", Path: t.TempDir(), IsPrimary: true},
		{ID: "second", Label: "two", Path: t.TempDir()},
	}
	for _, active := range roots {
		for _, root := range roots {
			for _, label := range roots {
				for _, rel := range []string{".", label.Label, "@" + label.Label, "@" + label.Label + "/file"} {
					abs := filepath.Join(root.Path, filepath.FromSlash(rel))
					displays := []string{
						projectroot.DisplayPath(roots, active.ID, root.ID, rel),
						projectroot.Qualify(roots, active.ID, root, abs),
						projectroot.DisplayAbsolute(roots, active.ID, abs),
					}
					for _, display := range displays {
						got, ref, err := projectroot.ResolveAbs(roots, active.ID, display)
						contractcheck.FailErr(t, "resolve displayed path", err)
						if display != displays[0] || got != abs || ref.ID != root.ID {
							t.Fatalf("active %s, source %q: spellings %q resolve %q to %s %q", active.ID, abs, displays, display, ref.ID, got)
						}
					}
				}
			}
		}
	}
}
