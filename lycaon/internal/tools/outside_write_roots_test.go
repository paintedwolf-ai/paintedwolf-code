package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sensitivepath"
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

// The window observes the profile's grants beyond the project, outermost
// first, skipping the project inside one, and the session's scratch without
// its program temp.
func TestOutsideWriteRootsAreTheProfilesGrantsACFL19(t *testing.T) {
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
	if got, unobserved := outsideRootsContext().OutsideWriteRoots(); len(got) != 0 || len(unobserved) != 0 {
		t.Fatalf("outside write roots = %+v, %v, want none without a grant", got, unobserved)
	}
	tc := outsideRootsContext("/fl03-work/shared")
	tc.Source.OutsideRoot = projectroot.RootRef{}
	if got, _ := tc.OutsideWriteRoots(); len(got) != 0 {
		t.Fatalf("outside write roots = %+v, want none without an outside namespace", got)
	}
}

func TestExplicitUserDataTargetAndOverlapHandling(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	share := filepath.Join(home, ".local", "share")
	target := filepath.Join(share, "my-project")
	sibling := filepath.Join(share, "ambient-sibling")
	testutil.FailErr(t, "mkdir target", os.MkdirAll(target, 0o700))
	testutil.FailErr(t, "mkdir sibling", os.MkdirAll(sibling, 0o700))

	// On Darwin, ~/.local/share is an ambient OS default write root so no extra
	// GrantedWriteRoots entry is needed. On Linux, it requires an explicit grant.
	tc := outsideRootsContext()
	if runtime.GOOS != "darwin" {
		tc.Files.GrantedWriteRoots = []string{target}
	}
	tc.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: target, ExactFile: false}}

	got, unobserved := tc.OutsideWriteRoots()
	if len(unobserved) != 0 {
		t.Fatalf("unexpected unobserved: %v", unobserved)
	}
	if !slices.Equal(rootPaths(got), []string{target}) {
		t.Fatalf("outside write roots = %v, want [%s]", rootPaths(got), target)
	}
	if got[0].ExactFile {
		t.Fatalf("folder target unexpectedly marked ExactFile")
	}

	// Read-side RecordedLocation stays false (never widens read authority),
	// while RecordedWriteLocation allows the eligible strict user-data descendant.
	filePath := filepath.Join(target, "run.log")
	if _, _, ok := tc.RecordedLocation(filePath); ok && runtime.GOOS == "darwin" {
		t.Fatalf("RecordedLocation(%q) unexpectedly succeeded for unrecorded data root", filePath)
	}
	if root, _, ok := tc.RecordedWriteLocation(filePath); !ok || root.ID != "outside" {
		t.Fatalf("RecordedWriteLocation(%q) = (%v, %v), want outside", filePath, root, ok)
	}

	// Broad data-root declaration (~/.local/share) must NOT be observed.
	broadTC := outsideRootsContext()
	broadTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: share, ExactFile: false}}
	if broadGot, _ := broadTC.OutsideWriteRoots(); len(broadGot) != 0 {
		t.Fatalf("broad data-root declaration produced roots = %+v, want none", broadGot)
	}

	// Inherited broader ancestor grant (~) or unrelated active grant must NOT
	// widen observation when this action explicitly targets only my-project.
	inheritedTC := outsideRootsContext(home, filepath.Join(home, "unrelated-active-grant"))
	inheritedTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: target, ExactFile: false}}
	if inheritedGot, _ := inheritedTC.OutsideWriteRoots(); !slices.Equal(rootPaths(inheritedGot), []string{target}) {
		t.Fatalf("inherited grants widened explicit target scope: got %v, want [%s]", rootPaths(inheritedGot), target)
	}

	// Explicit overlapping targets declared on the SAME action (both ~ and ~/.local/share/my-project):
	// both must be kept so neither is dropped and ambient siblings stay omitted.
	overlapTC := outsideRootsContext(home)
	overlapTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{
		{Path: home, ExactFile: false},
		{Path: target, ExactFile: false},
	}
	overlapGot, _ := overlapTC.OutsideWriteRoots()
	paths := rootPaths(overlapGot)
	if !slices.Contains(paths, home) || !slices.Contains(paths, target) {
		t.Fatalf("overlapping roots = %v, want both %s and %s", paths, home, target)
	}
	if slices.Contains(paths, sibling) {
		t.Fatalf("ambient sibling %s leaked into outside roots %v", sibling, paths)
	}

	// Prior standing grant on a data subfolder WITHOUT a current-action explicit target
	// must NOT capture ambient changes on a later command.
	priorGrantTC := outsideRootsContext(target)
	if priorGot, _ := priorGrantTC.OutsideWriteRoots(); len(priorGot) != 0 {
		t.Fatalf("prior standing grant on data subfolder observed without explicit target: %+v", priorGot)
	}

	// XDG_STATE_HOME / ~/.local/state and whole data root stay excluded across all platforms.
	stateDir := filepath.Join(home, ".local", "state", "app")
	testutil.FailErr(t, "mkdir state", os.MkdirAll(stateDir, 0o700))
	stateTC := outsideRootsContext(stateDir)
	stateTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: stateDir, ExactFile: false}}
	if stateGot, _ := stateTC.OutsideWriteRoots(); len(stateGot) != 0 {
		t.Fatalf("state dir entered OutsideWriteRoots: %+v", stateGot)
	}
	if _, _, ok := stateTC.RecordedWriteLocation(filepath.Join(stateDir, "a.log")); ok {
		t.Fatal("state dir bypassed RecordedWriteLocation")
	}

	// Protected path (e.g. ~/.local/share/pki) stays excluded even when directly granted.
	protectedPKI := filepath.Join(share, "pki")
	testutil.FailErr(t, "mkdir pki", os.MkdirAll(protectedPKI, 0o700))
	protectedTC := outsideRootsContext(protectedPKI)
	if pGot, _ := protectedTC.OutsideWriteRoots(); len(pGot) != 0 {
		t.Fatalf("protected ~/.local/share/pki entered OutsideWriteRoots = %+v", pGot)
	}
	if _, _, ok := protectedTC.RecordedWriteLocation(filepath.Join(protectedPKI, "cert9.db")); ok {
		t.Fatal("protected ~/.local/share/pki bypassed RecordedWriteLocation")
	}

	// Missing authoritative policy fails closed through actual callers (OutsideWriteRoots + RecordedWriteLocation).
	confine.SetProtectedObservationPathsSource(nil)
	if closedGot, _ := tc.OutsideWriteRoots(); len(closedGot) != 0 {
		t.Fatalf("OutsideWriteRoots did not fail closed without policy: %+v", closedGot)
	}
	if _, _, ok := tc.RecordedWriteLocation(filePath); ok {
		t.Fatal("RecordedWriteLocation did not fail closed without policy")
	}
}

func TestExplicitExactFileTargetAndAuthorizationBoundary(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	targetFile := filepath.Join(home, ".local", "share", "my-project", "output.log")
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(targetFile), 0o700))

	// Exact-file target authorized via ApprovedFileAccess (or Darwin ambient data root).
	tc := outsideRootsContext()
	tc.Files.ApprovedFileAccess = []pathgrant.Path{{Path: targetFile, Access: pathgrant.AccessWrite}}
	tc.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: targetFile, ExactFile: true}}

	got, _ := tc.OutsideWriteRoots()
	if len(got) != 1 || got[0].Path != targetFile || !got[0].ExactFile {
		t.Fatalf("exact-file outside write roots = %+v, want ExactFile for %s", got, targetFile)
	}

	// Ungranted ordinary outside path declared in ExplicitWriteTargets without boundary authority is ignored.
	ungranted := filepath.Join(home, "ungranted-dir", "file.txt")
	unauthTC := outsideRootsContext()
	unauthTC.Files.ExplicitWriteTargets = []ExplicitWriteTarget{{Path: ungranted, ExactFile: true}}
	if unauthGot, _ := unauthTC.OutsideWriteRoots(); len(unauthGot) != 0 {
		t.Fatalf("ungranted explicit target produced roots = %+v, want none", unauthGot)
	}
}
