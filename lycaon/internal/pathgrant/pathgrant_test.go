package pathgrant

import (
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCanonicalBasicAndMissingPaths(t *testing.T) {
	base := t.TempDir()
	realBase := Canonical(base)
	if realBase == "" {
		t.Fatalf("Canonical(%q) returned empty", base)
	}

	linkRoot := t.TempDir()
	link := filepath.Join(linkRoot, "alias")
	testutil.FailErr(t, "create symlink", os.Symlink(base, link))

	existingDir := filepath.Join(base, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(existingDir, 0o755))
	existingFile := filepath.Join(existingDir, "note.txt")
	testutil.FailErr(t, "write file", os.WriteFile(existingFile, []byte("x"), 0o644))

	if got, want := Canonical(filepath.Join(link, "sub", "note.txt")), filepath.Join(realBase, "sub", "note.txt"); got != want {
		t.Fatalf("existing symlinked path = %q, want %q", got, want)
	}

	missingViaLink := filepath.Join(link, "newdir", "nested", "out.txt")
	missingViaReal := filepath.Join(realBase, "newdir", "nested", "out.txt")
	beforeLink := Canonical(missingViaLink)
	beforeReal := Canonical(missingViaReal)
	if beforeLink != beforeReal || beforeLink != filepath.Join(realBase, "newdir", "nested", "out.txt") {
		t.Fatalf("missing canonical mismatch: viaLink=%q viaReal=%q", beforeLink, beforeReal)
	}

	testutil.FailErr(t, "create missing dirs", os.MkdirAll(filepath.Join(base, "newdir", "nested"), 0o755))
	testutil.FailErr(t, "create missing file", os.WriteFile(filepath.Join(base, "newdir", "nested", "out.txt"), []byte("y"), 0o644))
	if after := Canonical(missingViaLink); after != beforeLink {
		t.Fatalf("canonical changed after creation: before=%q after=%q", beforeLink, after)
	}

	for _, bad := range []string{"", "   ", "relative/path", "./local", "../up", "~other/file", "foo\x00bar", "/tmp/bad\x00file"} {
		if got := Canonical(bad); got != "" {
			t.Fatalf("Canonical(%q) = %q, want empty", bad, got)
		}
	}
	if got := Canonical("/"); got != "/" {
		t.Fatalf("Canonical(\"/\") = %q, want \"/\"", got)
	}
}

func TestCanonicalTildeAndTmpAlias(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome := Canonical(home)

	if got := Canonical("~"); got != realHome {
		t.Fatalf("Canonical(\"~\") = %q, want %q", got, realHome)
	}
	if got, want := Canonical("~/missing/file.txt"), filepath.Join(realHome, "missing", "file.txt"); got != want {
		t.Fatalf("Canonical(\"~/missing/file.txt\") = %q, want %q", got, want)
	}

	if runtime.GOOS == "darwin" {
		if a, b := Canonical("/tmp/pw-ua01-missing/f.txt"), Canonical("/private/tmp/pw-ua01-missing/f.txt"); a != b || a != "/private/tmp/pw-ua01-missing/f.txt" {
			t.Fatalf("/tmp vs /private/tmp mismatch: %q vs %q", a, b)
		}
	}
}

// oracleCovers computes the expected coverage verdict purely from generated
// relative paths (forward-slash separated, no leading slash) without calling
// Covers.
func oracleCovers(grantRel string, grantAccess Access, tree bool, targetRel string, reqAccess Access) bool {
	if grantAccess != AccessWrite && grantAccess != reqAccess {
		return false
	}
	if targetRel == grantRel {
		return true
	}
	if !tree {
		return false
	}
	return strings.HasPrefix(targetRel, grantRel+"/")
}

// TestInvariantI1SpellingEquivalenceProperty verifies I1 against an independent
// oracle over generated grants (existing and missing, file and tree, read and
// write) and targets spelled directly, via a symlinked prefix, via ~, via
// /tmp <-> /private/tmp on macOS, with ".." segments, and with flipped case
// governed by confine.FoldsCase. It also verifies Decision 002 refusal edges
// (under regular file, symlink loop, unreadable folder) and missing-to-existing
// creation transitions inside the property.
func TestInvariantI1SpellingEquivalenceProperty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome := Canonical(home)

	linkParent := t.TempDir()
	homeLink := filepath.Join(linkParent, "home-link")
	testutil.FailErr(t, "symlink home", os.Symlink(home, homeLink))

	// Seed existing directories and files, including prefix-sharing names.
	for _, rel := range []string{"Alpha", "Alpha/Beta", "Alpha/BetaTwo", "Work"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(home, rel), 0o755))
	}
	for _, rel := range []string{"Alpha/One.txt", "Alpha/Beta/Two.txt", "Alpha/BetaTwo/Three.txt", "Work/Main.go"} {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(home, rel), []byte("ok"), 0o644))
	}

	// Unresolvable fixtures for Decision 002.
	loopPath := filepath.Join(home, "Loop")
	testutil.FailErr(t, "symlink loop", os.Symlink(loopPath, loopPath))
	lockedDir := filepath.Join(home, "Locked")
	testutil.FailErr(t, "mkdir locked", os.Mkdir(lockedDir, 0o700))
	testutil.FailErr(t, "chmod locked", os.Chmod(lockedDir, 0))
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

	// Candidate relative paths mixing existing, missing, and prefix-sharing names.
	candidates := []string{
		"Alpha",
		"Alpha/Beta",
		"Alpha/BetaTwo",
		"Alpha/One.txt",
		"Alpha/Beta/Two.txt",
		"Alpha/BetaTwo/Three.txt",
		"Alpha/Missing",
		"Alpha/MissingDir",
		"Alpha/MissingDir/Deep.txt",
		"Alpha/Missing/File.txt",
		"Work",
		"Work/Main.go",
		"Work/NewSub/File.swift",
		"AbsentRoot",
		"AbsentRoot/Child.txt",
		"AbsentRoot/Sub/Leaf.txt",
	}

	folds := confine.FoldsCase(realHome)
	rng := rand.New(rand.NewSource(20261206))
	accesses := []Access{AccessRead, AccessWrite}

	sep := string(filepath.Separator)
	spellings := func(rel string) []string {
		relNative := filepath.FromSlash(rel)
		// Compose raw dot and parent re-entry paths without filepath.Join so
		// uncleaned segments reach Canonical, Covers, and CoversCanonicalTarget.
		out := []string{
			filepath.Join(home, rel),
			filepath.Join(realHome, rel),
			filepath.Join(homeLink, rel),
			"~/" + rel,
			home + sep + "." + sep + relNative,
			home + sep + "Alpha" + sep + ".." + sep + relNative,
		}
		// Trailing slash is a valid spelling only for directories and absent paths,
		// not existing regular files (where POSIX returns ENOTDIR).
		if info, err := os.Stat(filepath.Join(home, rel)); err != nil || info.IsDir() {
			out = append(out, homeLink+sep+"Work"+sep+".."+sep+relNative+sep)
		}
		if runtime.GOOS == "darwin" {
			if rest, ok := strings.CutPrefix(realHome, "/private/tmp/"); ok {
				out = append(out, filepath.Join("/tmp", rest, rel))
			}
		}
		return out
	}

	// Verify the fixture spellings actually preserve raw "." and ".." segments
	// distinct from the cleaned path rather than collapsing via filepath.Join.
	for _, sampleRel := range []string{"Alpha/One.txt", "Work"} {
		clean := filepath.Join(home, sampleRel)
		var sawDot, sawParent bool
		for _, s := range spellings(sampleRel) {
			if s == clean {
				continue
			}
			if strings.Contains(s, sep+"."+sep) {
				sawDot = true
			}
			if strings.Contains(s, sep+".."+sep) {
				sawParent = true
			}
		}
		if !sawDot || !sawParent {
			t.Fatalf("spellings(%q) missing uncleaned dot/parent variants (dot=%v parent=%v): %v", sampleRel, sawDot, sawParent, spellings(sampleRel))
		}
	}

	checkPair := func(label, grantRel string, grantAccess Access, tree bool, targetRel string, reqAccess Access) {
		t.Helper()
		want := oracleCovers(grantRel, grantAccess, tree, targetRel, reqAccess)
		grantSpellings := spellings(grantRel)
		targetSpellings := spellings(targetRel)

		for _, gs := range grantSpellings {
			g := Path{Path: gs, Access: grantAccess, Tree: tree}
			for _, ts := range targetSpellings {
				if got := Covers(g, ts, reqAccess); got != want {
					t.Fatalf("%s: Covers(%+v, %q, %s) = %v, want %v (oracle)",
						label, g, ts, reqAccess, got, want)
				}
				if got := CoversCanonicalTarget(g, Canonical(ts), reqAccess); got != want {
					t.Fatalf("%s: CoversCanonicalTarget(%+v, %q, %s) = %v, want %v (oracle)",
						label, g, ts, reqAccess, got, want)
				}
			}
		}

		// Case-variant spelling of the target: governed by volume case folding.
		flippedRel := flipCase(targetRel)
		if flippedRel != targetRel {
			flippedTarget := filepath.Join(realHome, flippedRel)
			wantFlipped := false
			if folds {
				wantFlipped = want
			}
			baseGrant := Path{Path: grantSpellings[0], Access: grantAccess, Tree: tree}
			if got := Covers(baseGrant, flippedTarget, reqAccess); got != wantFlipped {
				t.Fatalf("%s: case variant (folds=%v): grant=%+v target=%q flipped=%q req=%s got=%v want=%v",
					label, folds, baseGrant, targetRel, flippedRel, reqAccess, got, wantFlipped)
			}
		}
	}

	for iter := 0; iter < 250; iter++ {
		grantRel := candidates[rng.Intn(len(candidates))]
		targetRel := candidates[rng.Intn(len(candidates))]
		grantAccess := accesses[rng.Intn(len(accesses))]
		reqAccess := accesses[rng.Intn(len(accesses))]
		tree := rng.Intn(2) == 0
		checkPair("matrix", grantRel, grantAccess, tree, targetRel, reqAccess)
	}

	// Explicit segment-boundary prefix checks against the oracle.
	checkPair("prefix-boundary-beta", "Alpha/Beta", AccessWrite, true, "Alpha/BetaTwo/Three.txt", AccessRead)
	checkPair("prefix-boundary-missing", "Alpha/Missing", AccessWrite, true, "Alpha/MissingDir/Deep.txt", AccessWrite)

	assertDecision002RefusalEdges(t, home, homeLink)
	assertMissingToExistingTransitions(t, home, accesses, checkPair)
	assertDarwinTmpNonexistentCoverage(t)
}

func assertDecision002RefusalEdges(t *testing.T, home, homeLink string) {
	t.Helper()
	alphaTree := Path{Path: filepath.Join(homeLink, "Alpha"), Access: AccessWrite, Tree: true}
	rootTree := Path{Path: "/", Access: AccessWrite, Tree: true}
	underFile := filepath.Join(home, "Alpha/One.txt/x")
	if got := Canonical(underFile); got != "" {
		t.Fatalf("Canonical(%q) = %q, want empty", underFile, got)
	}
	if Covers(alphaTree, underFile, AccessRead) || Covers(rootTree, underFile, AccessWrite) {
		t.Fatalf("path under regular file %q must not be covered by Alpha or /", underFile)
	}
	if Covers(Path{Path: underFile, Access: AccessWrite, Tree: true}, filepath.Join(home, "Alpha/One.txt"), AccessRead) {
		t.Fatalf("grant on unresolvable path %q must cover nothing", underFile)
	}

	loopTarget := filepath.Join(home, "Loop/child")
	if got := Canonical(loopTarget); got != "" {
		t.Fatalf("Canonical(%q) = %q, want empty", loopTarget, got)
	}
	if Covers(rootTree, loopTarget, AccessRead) || Covers(rootTree, loopTarget, AccessWrite) {
		t.Fatalf("symlink loop %q must not be covered by /", loopTarget)
	}
	if Covers(Path{Path: loopTarget, Access: AccessWrite, Tree: true}, filepath.Join(home, "Alpha/One.txt"), AccessRead) {
		t.Fatalf("symlink loop grant must cover nothing")
	}

	if os.Geteuid() != 0 {
		lockedTarget := filepath.Join(home, "Locked/child")
		if got := Canonical(lockedTarget); got != "" {
			t.Fatalf("Canonical(%q) = %q, want empty", lockedTarget, got)
		}
		if Covers(rootTree, lockedTarget, AccessRead) || Covers(rootTree, lockedTarget, AccessWrite) {
			t.Fatalf("unreadable folder target %q must not be covered by /", lockedTarget)
		}
		if Covers(Path{Path: lockedTarget, Access: AccessWrite, Tree: true}, filepath.Join(home, "Alpha/One.txt"), AccessRead) {
			t.Fatalf("unreadable folder grant must cover nothing")
		}
	}
}

func assertMissingToExistingTransitions(t *testing.T, home string, accesses []Access, checkPair func(string, string, Access, bool, string, Access)) {
	t.Helper()
	type transition struct {
		grantRel  string
		targetRel string
		tree      bool
		isFile    bool
	}
	transitions := []transition{
		{grantRel: "CreatedTree", targetRel: "CreatedTree/Sub/Out.txt", tree: true, isFile: true},
		{grantRel: "CreatedExact/Only.txt", targetRel: "CreatedExact/Only.txt", tree: false, isFile: true},
		{grantRel: "CreatedExact/Only.txt", targetRel: "CreatedExact/Sibling.txt", tree: false, isFile: true},
		{grantRel: "CreatedDir", targetRel: "CreatedDir", tree: true, isFile: false},
	}
	for _, tr := range transitions {
		for _, ga := range accesses {
			for _, ra := range accesses {
				checkPair("before-create", tr.grantRel, ga, tr.tree, tr.targetRel, ra)
			}
		}
		targetFull := filepath.Join(home, tr.targetRel)
		if tr.isFile {
			testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(targetFull), 0o755))
			testutil.FailErr(t, "create file", os.WriteFile(targetFull, []byte("created"), 0o644))
		} else {
			testutil.FailErr(t, "mkdir target", os.MkdirAll(targetFull, 0o755))
		}
		for _, ga := range accesses {
			for _, ra := range accesses {
				checkPair("after-create", tr.grantRel, ga, tr.tree, tr.targetRel, ra)
			}
		}
	}
}

func assertDarwinTmpNonexistentCoverage(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	g := Path{Path: "/tmp/pw-ua01-nonexistent-dir", Access: AccessWrite, Tree: true}
	if !Covers(g, "/private/tmp/pw-ua01-nonexistent-dir/file.txt", AccessWrite) {
		t.Fatal("expected /tmp tree grant to cover /private/tmp missing descendant")
	}
	if !Covers(g, "/private/tmp/pw-ua01-nonexistent-dir/file.txt", AccessRead) {
		t.Fatal("expected write grant to cover read")
	}
	readOnly := Path{Path: "/tmp/pw-ua01-nonexistent-dir", Access: AccessRead, Tree: true}
	if Covers(readOnly, "/tmp/pw-ua01-nonexistent-dir/file.txt", AccessWrite) {
		t.Fatal("read grant must not cover write")
	}
}

func flipCase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - ('a' - 'A'))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestCoversRefusesSymlinkEscapeAndDotDotTraversal(t *testing.T) {
	base := t.TempDir()
	realBase := Canonical(base)
	granted := filepath.Join(realBase, "granted")
	outsideSub := filepath.Join(realBase, "outside", "sub")
	testutil.FailErr(t, "mkdir granted", os.MkdirAll(granted, 0o755))
	testutil.FailErr(t, "mkdir outside/sub", os.MkdirAll(outsideSub, 0o755))
	outsideExisting := filepath.Join(realBase, "outside", "secret.txt")
	testutil.FailErr(t, "write secret", os.WriteFile(outsideExisting, []byte("x"), 0o600))

	testutil.FailErr(t, "symlink escape", os.Symlink(outsideSub, filepath.Join(granted, "link")))
	testutil.FailErr(t, "dangling escape", os.Symlink(filepath.Join(realBase, "outside", "missing_sub"), filepath.Join(granted, "dangling")))

	grant := Path{Path: granted, Access: AccessWrite, Tree: true}
	escapedTargets := []string{
		filepath.Join(granted, "link", "leaf.txt"),
		granted + "/link/../secret.txt",
		granted + "/link/../missing_secret.txt",
		filepath.Join(granted, "dangling", "leaf.txt"),
		granted + "/dangling/../missing_secret.txt",
		granted + "/../outside/secret.txt",
	}
	for _, target := range escapedTargets {
		if Covers(grant, target, AccessRead) || Covers(grant, target, AccessWrite) {
			t.Fatalf("grant on %q must not cover escaped target %q (canonical=%q)", granted, target, Canonical(target))
		}
	}

	// Exact root grant covers "/" only, not descendants; tree root grant covers descendants.
	exactRoot := Path{Path: "/", Access: AccessWrite, Tree: false}
	if !Covers(exactRoot, "/", AccessRead) || Covers(exactRoot, granted, AccessRead) {
		t.Fatalf("exact root grant must cover / only")
	}
	treeRoot := Path{Path: "/", Access: AccessWrite, Tree: true}
	if !Covers(treeRoot, "/", AccessRead) || !Covers(treeRoot, granted, AccessWrite) {
		t.Fatalf("tree root grant must cover / and descendants")
	}

	// Symlinked HOME with ~/../ must resolve HOME's symlink before applying "..".
	t.Setenv("HOME", filepath.Join(granted, "link"))
	if got, want := Canonical("~/../secret.txt"), outsideExisting; got != want {
		t.Fatalf("Canonical(\"~/../secret.txt\") = %q, want %q", got, want)
	}
	if Covers(grant, "~/../secret.txt", AccessRead) {
		t.Fatalf("grant on %q must not cover ~/../secret.txt escaping via symlinked HOME", granted)
	}
}

func TestCanonicalAndCoversPreserveEdgeWhitespace(t *testing.T) {
	base := Canonical(t.TempDir())
	plain := filepath.Join(base, "a")
	trailing := filepath.Join(base, "a ")
	if got := Canonical(trailing); got != trailing {
		t.Fatalf("Canonical(%q) = %q, want %q", trailing, got, trailing)
	}
	grant := Path{Path: plain, Access: AccessWrite, Tree: false}
	if Covers(grant, trailing, AccessRead) {
		t.Fatalf("grant on %q must not cover %q", plain, trailing)
	}
	spaceGrant := Path{Path: trailing, Access: AccessWrite, Tree: false}
	if Covers(spaceGrant, plain, AccessRead) {
		t.Fatalf("grant on %q must not cover %q", trailing, plain)
	}
}
