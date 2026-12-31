package projectroot

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A bare relative path resolves in the session's active root; @label/ and
// $variable/ select any attached root, whichever root is active.
func TestResolveAbsTwoRoots(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "lycaon")
	secondary := filepath.Join(dir, "lycaon-den")
	for _, p := range []string{primary, secondary} {
		if err := os.MkdirAll(filepath.Join(p, "src"), 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}
	roots := []RootRef{
		{ID: "p", Label: "lycaon", Path: primary, IsPrimary: true},
		{ID: "d", Label: "lycaon-den", Variable: "lycaon_den", Path: secondary, IsPrimary: false},
	}
	for _, tc := range []struct {
		active, input, wantRoot, wantAbs, wantDisplay string
	}{
		{"p", "@lycaon-den/src", "d", filepath.Join(secondary, "src"), "@lycaon-den/src"},
		{"p", "@lycaon/src", "p", filepath.Join(primary, "src"), "src"},
		{"p", "src", "p", filepath.Join(primary, "src"), "src"},
		{"d", "@lycaon-den/src", "d", filepath.Join(secondary, "src"), "src"},
		{"d", "@lycaon/src", "p", filepath.Join(primary, "src"), "@lycaon/src"},
		{"d", "src", "d", filepath.Join(secondary, "src"), "src"},
		{"p", "$lycaon_den/src", "d", filepath.Join(secondary, "src"), "@lycaon-den/src"},
		{"p", "${lycaon_den}/src", "d", filepath.Join(secondary, "src"), "@lycaon-den/src"},
		{"d", "$lycaon_den", "d", secondary, "."},
		// A name no folder carries, or one written as a file, stays a file name.
		{"p", "$id/page.tsx", "p", filepath.Join(primary, "$id", "page.tsx"), "./$id/page.tsx"},
		{"p", "./$lycaon_den/src", "p", filepath.Join(primary, "$lycaon_den", "src"), "./$lycaon_den/src"},
	} {
		abs, root, err := ResolveAbs(roots, tc.active, tc.input)
		testutil.FailErr(t, "ResolveAbs "+tc.input, err)
		if abs != tc.wantAbs || root.ID != tc.wantRoot {
			t.Fatalf("active %s: ResolveAbs(%q) = %q in %q, want %q in %q", tc.active, tc.input, abs, root.ID, tc.wantAbs, tc.wantRoot)
		}
		if display := Qualify(roots, tc.active, root, abs); display != tc.wantDisplay {
			t.Fatalf("active %s: Qualify(%q) = %q, want %q", tc.active, tc.input, display, tc.wantDisplay)
		}
	}
}

func TestDisplayPathKeysOnActiveRoot(t *testing.T) {
	roots := []RootRef{
		{ID: "p", Label: "lycaon", Path: t.TempDir(), IsPrimary: true},
		{ID: "d", Label: "lycaon-den", Path: t.TempDir(), IsPrimary: false},
	}
	cases := []struct {
		activeRootID string
		rootID       string
		rel          string
		want         string
	}{
		// Active root displays bare.
		{"d", "d", "src/foo.go", "src/foo.go"},
		{"d", "d", ".", "."},
		{"d", "d", "", "."},
		// Other roots keep the @label prefix.
		{"d", "p", "src/foo.go", "@lycaon/src/foo.go"},
		{"d", "p", ".", "@lycaon"},
		{"d", "p", "", "@lycaon"},
		// Empty activeRootID falls back to primary.
		{"", "p", "src/foo.go", "src/foo.go"},
		// A bare path that starts like a label is written so it cannot read as one.
		{"d", "d", "@types/index.d.ts", "./@types/index.d.ts"},
		{"d", "p", "@types/index.d.ts", "@lycaon/@types/index.d.ts"},
		{"", "d", "src/foo.go", "@lycaon-den/src/foo.go"},
		// Active == primary is byte-identical to the old primary-qualified output.
		{"p", "p", "src/foo.go", "src/foo.go"},
		{"p", "d", "src/foo.go", "@lycaon-den/src/foo.go"},
		// Unlabeled roots always display bare relative paths.
		{"d", "u", "src/foo.go", "src/foo.go"},
	}
	for _, tc := range cases {
		if got := DisplayPath(roots, tc.activeRootID, tc.rootID, tc.rel); got != tc.want {
			t.Fatalf("DisplayPath(active=%q, root=%q, rel=%q) = %q want %q", tc.activeRootID, tc.rootID, tc.rel, got, tc.want)
		}
	}
}

func TestDisplayPathMatchesSharedWirePathCases(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "lycaon-den", "shared", "wire-path-cases.json"))
	testutil.FailErr(t, "read shared wire path cases", err)
	var rows [][]string
	testutil.FailErr(t, "decode shared wire path cases", json.Unmarshal(raw, &rows))
	if len(rows) == 0 {
		t.Fatal("shared wire path cases must not be empty")
	}
	primary := t.TempDir()
	roots := []RootRef{
		{ID: "p", Label: "lycaon", Path: primary, IsPrimary: true},
		{ID: "d", Label: "lycaon-den", Path: t.TempDir(), IsPrimary: false},
	}
	for i, row := range rows {
		if len(row) != 2 {
			t.Fatalf("row %d: expected [rawRel, encoded], got %v", i, row)
		}
		rawRel, want := row[0], row[1]
		if got := DisplayPath(roots, "p", "p", rawRel); got != want {
			t.Errorf("DisplayPath(%q) = %q, want %q", rawRel, got, want)
		}
		abs, root, err := ResolveAbs(roots, "p", want)
		testutil.FailErr(t, "ResolveAbs "+want, err)
		wantAbs := filepath.Join(primary, filepath.FromSlash(rawRel))
		if abs != wantAbs || root.ID != "p" {
			t.Errorf("ResolveAbs(%q) = (%q, %q), want (%q, %q)", want, abs, root.ID, wantAbs, "p")
		}
	}
}

func TestQualifyKeysOnActiveRoot(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	roots := []RootRef{
		{ID: "p", Label: "lycaon", Path: primary, IsPrimary: true},
		{ID: "d", Label: "lycaon-den", Path: secondary, IsPrimary: false},
	}
	cases := []struct {
		activeRootID string
		root         RootRef
		abs          string
		want         string
	}{
		{"d", roots[1], filepath.Join(secondary, "src", "foo.go"), "src/foo.go"},
		{"d", roots[1], secondary, "."},
		{"d", roots[0], filepath.Join(primary, "src", "foo.go"), "@lycaon/src/foo.go"},
		{"d", roots[0], primary, "@lycaon"},
		{"", roots[0], filepath.Join(primary, "src", "foo.go"), "src/foo.go"},
		{"", roots[1], filepath.Join(secondary, "src", "foo.go"), "@lycaon-den/src/foo.go"},
		{"p", roots[0], filepath.Join(primary, "src", "foo.go"), "src/foo.go"},
		{"p", roots[1], filepath.Join(secondary, "src", "foo.go"), "@lycaon-den/src/foo.go"},
	}
	for _, tc := range cases {
		if got := Qualify(roots, tc.activeRootID, tc.root, tc.abs); got != tc.want {
			t.Fatalf("Qualify(active=%q, root=%q, abs=%q) = %q want %q", tc.activeRootID, tc.root.ID, tc.abs, got, tc.want)
		}
	}
}

func TestQualifyDisplayRoundTripActiveSecondary(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	roots := []RootRef{
		{ID: "p", Label: "lycaon", Path: primary, IsPrimary: true},
		{ID: "d", Label: "lycaon-den", Path: secondary, IsPrimary: false},
	}
	for _, active := range []string{"", "p", "d"} {
		for _, root := range roots {
			for _, rel := range []string{".", "src", "src/foo.go", "a b/c.txt"} {
				abs := filepath.Join(root.Path, filepath.FromSlash(rel))
				display := DisplayPath(roots, active, root.ID, rel)
				gotAbs, gotRoot, err := ResolveAbs(roots, active, display)
				if err != nil {
					t.Fatalf("ResolveAbs(active=%q, %q) failed: %v", active, display, err)
				}
				if gotAbs != abs || gotRoot.ID != root.ID {
					t.Fatalf("round trip active=%q: %q -> (%q, %q) want (%q, %q)", active, display, gotAbs, gotRoot.ID, abs, root.ID)
				}
			}
		}
	}
}

func TestResolveAbsUnknownLabel(t *testing.T) {
	roots := []RootRef{{ID: "p", Label: "lycaon", Path: t.TempDir(), IsPrimary: true}}
	_, _, err := ResolveAbs(roots, "p", "@missing/foo")
	if !errors.Is(err, ErrUnknownRootLabel) {
		t.Fatalf("ResolveAbs unknown label = %v want ErrUnknownRootLabel", err)
	}
}

func TestResolveAbsDoesNotRepairQualifiedLabels(t *testing.T) {
	roots := []RootRef{{ID: "p", Label: "main", Path: t.TempDir(), IsPrimary: true}}
	_, _, err := ResolveAbs(roots, "p", "@main /foo")
	if !errors.Is(err, ErrUnknownRootLabel) {
		t.Fatalf("err = %v, want ErrUnknownRootLabel", err)
	}
}

func TestBranchDirIsStableAcrossLabelRename(t *testing.T) {
	primary := t.TempDir()
	secondary := t.TempDir()
	before := []RootRef{
		{ID: "root-primary", Label: "before-primary", Path: primary, IsPrimary: true},
		{ID: "root-secondary", Label: "before-secondary", Path: secondary},
	}
	after := []RootRef{
		{ID: "root-primary", Label: "after-primary", Path: primary, IsPrimary: true},
		{ID: "root-secondary", Label: "after-secondary", Path: secondary},
	}

	// Active root preserves its physical branch path across label rename.
	activeRelBefore, activeDispBefore, err := WorkerBranchRelative(before, "root-primary", "src/main.go")
	testutil.FailErr(t, "active WorkerBranchRelative before rename", err)
	activeRelAfter, activeDispAfter, err := WorkerBranchRelative(after, "root-primary", "src/main.go")
	testutil.FailErr(t, "active WorkerBranchRelative after rename", err)
	if activeRelAfter != activeRelBefore {
		t.Fatalf("active branch path changed after label rename: %q != %q", activeRelAfter, activeRelBefore)
	}
	if activeDispBefore != "src/main.go" || activeDispAfter != "src/main.go" {
		t.Fatalf("active display paths = (%q, %q), want src/main.go", activeDispBefore, activeDispAfter)
	}
	if gotRoot, ok := RootForBranchRel(after, activeRelBefore); !ok || gotRoot.ID != "root-primary" || gotRoot.Label != "after-primary" {
		t.Fatalf("RootForBranchRel(active) = (%+v, %v), want root-primary/after-primary", gotRoot, ok)
	}

	// Non-active secondary root preserves its physical branch path while display updates to the new label.
	secRelBefore, secDispBefore, err := WorkerBranchRelative(before, "root-primary", "@before-secondary/src/app.go")
	testutil.FailErr(t, "secondary WorkerBranchRelative before rename", err)
	secRelAfter, secDispAfter, err := WorkerBranchRelative(after, "root-primary", "@after-secondary/src/app.go")
	testutil.FailErr(t, "secondary WorkerBranchRelative after rename", err)
	if secRelAfter != secRelBefore {
		t.Fatalf("secondary branch path changed after label rename: %q != %q", secRelAfter, secRelBefore)
	}
	if secDispBefore != "@before-secondary/src/app.go" || secDispAfter != "@after-secondary/src/app.go" {
		t.Fatalf("secondary display paths = (%q, %q)", secDispBefore, secDispAfter)
	}
	if gotRoot, ok := RootForBranchRel(after, secRelBefore); !ok || gotRoot.ID != "root-secondary" || gotRoot.Label != "after-secondary" {
		t.Fatalf("RootForBranchRel(secondary) = (%+v, %v), want root-secondary/after-secondary", gotRoot, ok)
	}

	// When secondary is active, primary's display updates while both physical branch paths stay identical.
	primRelAsInactive, primDispAsInactive, err := WorkerBranchRelative(after, "root-secondary", "@after-primary/src/main.go")
	testutil.FailErr(t, "primary WorkerBranchRelative while secondary active", err)
	if primRelAsInactive != activeRelBefore || primDispAsInactive != "@after-primary/src/main.go" {
		t.Fatalf("primary while secondary active = (%q, %q), want (%q, @after-primary/src/main.go)", primRelAsInactive, primDispAsInactive, activeRelBefore)
	}

	// Distinct root IDs with identical labels must map to distinct physical branch paths.
	distinctSecondary := []RootRef{
		{ID: "root-primary", Label: "after-primary", Path: primary, IsPrimary: true},
		{ID: "root-other", Label: "after-secondary", Path: secondary},
	}
	otherSecRel, otherSecDisp, err := WorkerBranchRelative(distinctSecondary, "root-primary", "@after-secondary/src/app.go")
	testutil.FailErr(t, "distinct secondary WorkerBranchRelative", err)
	if otherSecDisp != secDispAfter {
		t.Fatalf("distinct secondary display = %q, want %q", otherSecDisp, secDispAfter)
	}
	if otherSecRel == secRelAfter {
		t.Fatalf("distinct secondary root IDs collided on branch path %q", otherSecRel)
	}

	distinctActive := []RootRef{
		{ID: "root-primary-other", Label: "after-primary", Path: primary, IsPrimary: true},
		{ID: "root-secondary", Label: "after-secondary", Path: secondary},
	}
	otherActiveRel, _, err := WorkerBranchRelative(distinctActive, "root-primary-other", "src/main.go")
	testutil.FailErr(t, "distinct active WorkerBranchRelative", err)
	if otherActiveRel == activeRelAfter {
		t.Fatalf("distinct active root IDs collided on branch path %q", otherActiveRel)
	}
}

func TestResolveAbsNoRoots(t *testing.T) {
	_, _, err := ResolveAbs(nil, "", "src/foo")
	if !errors.Is(err, ErrNoProjectRoots) {
		t.Fatalf("err = %v want ErrNoProjectRoots", err)
	}
}

func TestIsUnionDiscoveryPath(t *testing.T) {
	for _, p := range []string{"", ".", "./", "src/foo"} {
		want := p == "" || p == "." || p == "./"
		if got := IsUnionDiscoveryPath(p); got != want {
			t.Fatalf("IsUnionDiscoveryPath(%q) = %v want %v", p, got, want)
		}
	}
}

func TestActiveRootAndScopeRel(t *testing.T) {
	roots := []RootRef{{ID: "p", Label: "lycaon", Path: "/tmp/lycaon", IsPrimary: true}}
	active, err := ActiveRoot(roots, "")
	if err != nil || active.ID != "p" {
		t.Fatalf("ActiveRoot = %+v err=%v", active, err)
	}
	rel := ScopeRel(active, "/tmp/lycaon/src/foo.go")
	if rel != "src/foo.go" {
		t.Fatalf("ScopeRel = %q", rel)
	}
}

func TestIsVirtualRootLabel(t *testing.T) {
	if !IsVirtualRootLabel("scratch") || !IsVirtualRootLabel("SCRATCH") || !IsVirtualRootLabel(" Scratch ") {
		t.Fatal("IsVirtualRootLabel must recognize scratch variants")
	}
	if IsVirtualRootLabel("main") || IsVirtualRootLabel("draft") || IsVirtualRootLabel("") {
		t.Fatal("IsVirtualRootLabel must reject non-virtual roots")
	}
}

// INV-WR-05: an approved outside-root folder renders as its canonical
// absolute path, not a bare relative path.
func TestQualifyExternalRootRendersAbsolutePath(t *testing.T) {
	primary := t.TempDir()
	grant := t.TempDir()
	roots := []RootRef{{ID: "p", Label: "lycaon", Path: primary, IsPrimary: true}}
	external := RootRef{Path: grant, External: true}
	cases := []struct {
		abs  string
		want string
	}{
		{grant, filepath.ToSlash(grant)},
		{filepath.Join(grant, "sub", "file.txt"), filepath.ToSlash(filepath.Join(grant, "sub", "file.txt"))},
	}
	for _, tc := range cases {
		if got := Qualify(roots, "p", external, tc.abs); got != tc.want {
			t.Fatalf("Qualify(external, %q) = %q want %q", tc.abs, got, tc.want)
		}
	}
	// The grant path must not leak through the attached-root spellings even
	// when it sits under the primary root's parent.
	if got := Qualify(roots, "p", external, grant); got != filepath.ToSlash(grant) {
		t.Fatalf("Qualify(external grant root) = %q want %q", got, filepath.ToSlash(grant))
	}
}

// A displayed path resolves back to the root and file it names.
func TestDisplayPathResolvesBackToItsRoot(t *testing.T) {
	roots := []RootRef{
		{ID: "p", Label: "app", Path: t.TempDir(), IsPrimary: true},
		{ID: "d", Label: "types", Path: t.TempDir()},
	}
	for _, tc := range []struct{ rootID, rel string }{{"p", "@types/index.d.ts"}, {"p", "src/a.go"}, {"d", "@scope/pkg"}, {"d", "x.md"}} {
		display := DisplayPath(roots, "p", tc.rootID, tc.rel)
		abs, root, err := ResolveAbs(roots, "p", display)
		if err != nil || root.ID != tc.rootID || abs != filepath.Join(root.Path, filepath.FromSlash(tc.rel)) {
			t.Errorf("%s %q displays as %q and resolves to %q in %q (%v)", tc.rootID, tc.rel, display, abs, root.ID, err)
		}
	}
}
