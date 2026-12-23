package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func outsideRootsContext(granted ...string) ToolContext {
	tc := ToolContext{Source: InvocationSource{
		Roots:       []projectroot.RootRef{{ID: "root", Path: "/fl03-work/shared/project", IsPrimary: true}},
		OutsideRoot: projectroot.OutsideRef("outside"),
	}}
	tc.Files.GrantedWriteRoots = granted
	return tc
}

func rootPaths(roots []OutsideWriteRoot) []string {
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root.Path)
	}
	return paths
}

func installBundledProtectedPaths(t *testing.T) {
	t.Helper()
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })
}

// The window observes current-action programmatic grants beyond the project,
// outermost first, skipping the project inside one, and the session's scratch
// without its program temp.
func TestOutsideWriteRootsAreTheProfilesGrantsACFL19(t *testing.T) {
	installBundledProtectedPaths(t)
	scratch := fspath.CanonicalPath(t.TempDir())
	temp := enginepaths.ProgramTempUnder(scratch)
	if err := os.Mkdir(temp, 0o700); err != nil {
		testutil.FailErr(t, "os.Mkdir failed", err)
	}
	tc := outsideRootsContext("/fl03-work/shared", "/fl03-work/shared/nested", "/fl03-work/other", "/fl03-work/shared/project/build")
	tc.Host.SessionScratchDir = scratch
	got, unobserved := tc.OutsideWriteRoots()
	if paths := rootPaths(got); !slices.Equal(paths, []string{"/fl03-work/other", "/fl03-work/shared", scratch}) || len(unobserved) != 0 {
		t.Fatalf("outside write roots = %v, unobserved %v", paths, unobserved)
	}
	if !slices.Contains(got[1].Omit, "/fl03-work/shared/project") {
		t.Fatalf("shared root omits %v, want the attached root", got[1].Omit)
	}
	if len(got[0].Omit) != 0 {
		t.Fatalf("other root omits %v", got[0].Omit)
	}
	if !slices.Equal(got[2].Omit, []string{temp}) {
		t.Fatalf("scratch omits %v, want its program temp", got[2].Omit)
	}
}

// A whole shared temp location is reported instead of compared; a folder
// granted inside one is compared like any other.
func TestSharedTempLocationIsNeverComparedWhole(t *testing.T) {
	installBundledProtectedPaths(t)
	whole := fspath.CanonicalPath(t.TempDir())
	t.Setenv("TMPDIR", whole)
	if !slices.Contains(confine.HostTemporaryLocations(), whole) {
		t.Fatalf("%s is not a shared temp location", whole)
	}
	narrow := filepath.Join(whole, "build")
	if err := os.Mkdir(narrow, 0o700); err != nil {
		testutil.FailErr(t, "os.Mkdir failed", err)
	}
	got, unobserved := outsideRootsContext(whole, narrow).OutsideWriteRoots()
	if !slices.Equal(unobserved, []string{whole}) {
		t.Fatalf("unobserved = %v, want %s", unobserved, whole)
	}
	if paths := rootPaths(got); !slices.Contains(paths, narrow) || slices.Contains(paths, whole) {
		t.Fatalf("outside write roots = %v, want %s and not %s", paths, narrow, whole)
	}
}

func TestNoGrantedWriteRootObservesNothingOutsideACFL19(t *testing.T) {
	installBundledProtectedPaths(t)
	if got, unobserved := outsideRootsContext().OutsideWriteRoots(); len(got) != 0 || len(unobserved) != 0 {
		t.Fatalf("outside write roots = %+v, %v, want none without a grant", got, unobserved)
	}
	tc := outsideRootsContext("/fl03-work/shared")
	tc.Source.OutsideRoot = projectroot.RootRef{}
	if got, _ := tc.OutsideWriteRoots(); len(got) != 0 {
		t.Fatalf("outside write roots = %+v, want none without an outside namespace", got)
	}
}

func TestOutsideWriteRootsLocationIndependentParityMatrix(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "custom-xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "")
	installBundledProtectedPaths(t)

	locations := []struct {
		name   string
		target string
	}{
		{name: "ordinary", target: filepath.Join(home, "work-ordinary", "target-a")},
		{name: "same_basename_unrelated_parent", target: filepath.Join(home, "unrelated-parent", "secrets")},
		{name: "configured_xdg_data", target: filepath.Join(xdgData, "target-b")},
	}

	for _, loc := range locations {
		t.Run(loc.name, func(t *testing.T) {
			testutil.FailErr(t, "mkdir target", os.MkdirAll(loc.target, 0o700))

			// 1. Without a grant, even an explicit target produces nothing (no ambient grant).
			ungrantedTC := outsideRootsContext()
			ungrantedTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: loc.target}}
			if got, _ := ungrantedTC.OutsideWriteRoots(); len(got) != 0 {
				t.Fatalf("ungranted explicit target produced roots = %+v, want none", got)
			}

			// 2. Explicit current-action target + grant observes only that target,
			// even when unrelated grants also exist.
			explicitTC := outsideRootsContext(loc.target, filepath.Join(home, "unrelated-grant"))
			explicitTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: loc.target}}
			got, unobserved := explicitTC.OutsideWriteRoots()
			if len(unobserved) != 0 || !slices.Equal(rootPaths(got), []string{loc.target}) || !got[0].Explicit {
				t.Fatalf("explicit outside roots = %+v, unobserved %v, want [%s]", got, unobserved, loc.target)
			}
			if root, _, ok := explicitTC.RecordedWriteLocation(filepath.Join(loc.target, "out.log")); !ok || root.ID != "outside" {
				t.Fatalf("RecordedWriteLocation(%s) = (%v, %v), want outside", loc.target, root, ok)
			}

			// 3. Programmatic current-action root (not in StandingWriteRoots) is observed.
			progTC := outsideRootsContext(loc.target)
			if progGot, _ := progTC.OutsideWriteRoots(); !slices.Equal(rootPaths(progGot), []string{loc.target}) {
				t.Fatalf("programmatic root = %+v, want [%s]", progGot, loc.target)
			}

			// 4. Retained standing grant alone (no current-action explicit target) observes nothing.
			standingTC := outsideRootsContext(loc.target)
			standingTC.Files.StandingWriteRoots = []string{loc.target}
			if standingGot, _ := standingTC.OutsideWriteRoots(); len(standingGot) != 0 {
				t.Fatalf("standing-only grant observed without current-action target: %+v", standingGot)
			}
		})
	}

	// Missing protection provider fails closed uniformly for every location.
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(nil)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })
	for _, loc := range locations {
		tc := outsideRootsContext(loc.target)
		tc.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: loc.target}}
		if closedGot, _ := tc.OutsideWriteRoots(); len(closedGot) != 0 {
			t.Fatalf("%s: OutsideWriteRoots did not fail closed without policy: %+v", loc.name, closedGot)
		}
		if _, _, ok := tc.RecordedWriteLocation(filepath.Join(loc.target, "out.log")); ok {
			t.Fatalf("%s: RecordedWriteLocation did not fail closed without policy", loc.name)
		}
	}
}

func TestProtectedAndStatePathsStayExcludedEverywhere(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath", err)
	releaseProtected := sourcescope.RegisterProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { _ = releaseProtected(context.Background()) })

	stateDir := filepath.Join(home, ".local", "state", "app")
	for _, dir := range []string{stateDir, protectedVault} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
		tc := outsideRootsContext(dir)
		tc.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: dir}}
		if got, _ := tc.OutsideWriteRoots(); len(got) != 0 {
			t.Fatalf("excluded path %s entered OutsideWriteRoots: %+v", dir, got)
		}
		if _, _, ok := tc.RecordedWriteLocation(filepath.Join(dir, "a.log")); ok {
			t.Fatalf("excluded path %s bypassed RecordedWriteLocation", dir)
		}
	}
}

func TestExplicitExactFileTargetAndAuthorizationBoundary(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	installBundledProtectedPaths(t)

	targetFile := filepath.Join(home, "work-ordinary", "target-exact", "output.log")
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(targetFile), 0o700))

	tc := outsideRootsContext()
	tc.Files.ApprovedFileAccess = []pathgrant.Path{{Path: targetFile, Access: pathgrant.AccessWrite}}
	tc.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: targetFile, ExactFile: true}}

	got, _ := tc.OutsideWriteRoots()
	if len(got) != 1 || got[0].Path != targetFile || !got[0].ExactFile {
		t.Fatalf("exact-file outside write roots = %+v, want ExactFile for %s", got, targetFile)
	}

	ungranted := filepath.Join(home, "ungranted-dir", "file.txt")
	unauthTC := outsideRootsContext()
	unauthTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: ungranted, ExactFile: true}}
	if unauthGot, _ := unauthTC.OutsideWriteRoots(); len(unauthGot) != 0 {
		t.Fatalf("ungranted explicit target produced roots = %+v, want none", unauthGot)
	}
}
