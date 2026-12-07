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

	// Symlinked prefix pointing to base.
	linkRoot := t.TempDir()
	link := filepath.Join(linkRoot, "alias")
	testutil.FailErr(t, "create symlink", os.Symlink(base, link))

	// Existing file and missing nested path under both real and symlinked prefix.
	existingDir := filepath.Join(base, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(existingDir, 0o755))
	existingFile := filepath.Join(existingDir, "note.txt")
	testutil.FailErr(t, "write file", os.WriteFile(existingFile, []byte("x"), 0o644))

	if got, want := Canonical(filepath.Join(link, "sub", "note.txt")), filepath.Join(realBase, "sub", "note.txt"); got != want {
		t.Fatalf("existing symlinked path = %q, want %q", got, want)
	}

	// Missing directory and file: canonical spelling must match before and after creation.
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

	// Non-absolute and empty paths are rejected.
	for _, bad := range []string{"", "   ", "relative/path", "./local", "../up", "foo\x00bar", "/tmp/bad\x00file"} {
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

// TestInvariantI1SpellingEquivalenceProperty verifies I1 over generated grants
// (existing and missing, file and tree, read and write) and targets spelled
// directly, via a symlinked prefix, via ~, via /tmp <-> /private/tmp on macOS,
// with ".." segments, and with flipped case where the volume's case folding
// governs the verdict.
func TestInvariantI1SpellingEquivalenceProperty(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	realHome := Canonical(home)

	// Create a symlink alias pointing to home.
	linkParent := t.TempDir()
	homeLink := filepath.Join(linkParent, "home-link")
	testutil.FailErr(t, "symlink home", os.Symlink(home, homeLink))

	// Seed a few existing directories and files inside home.
	existingDirs := []string{"Alpha", "Alpha/Beta", "Work"}
	for _, rel := range existingDirs {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(home, rel), 0o755))
	}
	existingFiles := []string{"Alpha/One.txt", "Alpha/Beta/Two.txt", "Work/Main.go"}
	for _, rel := range existingFiles {
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(home, rel), []byte("ok"), 0o644))
	}

	// Candidate relative paths mixing existing and missing locations.
	candidates := []string{
		"Alpha",
		"Alpha/Beta",
		"Alpha/One.txt",
		"Alpha/Beta/Two.txt",
		"Alpha/MissingFile.txt",
		"Alpha/MissingDir",
		"Alpha/MissingDir/Deep.txt",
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

	spellings := func(rel string) []string {
		out := []string{
			filepath.Join(home, rel),
			filepath.Join(realHome, rel),
			filepath.Join(homeLink, rel),
			"~/" + rel,
			filepath.Join(home, "Alpha", "..", rel),
			filepath.Join(homeLink, "Work", "..", rel) + string(filepath.Separator),
		}
		// On macOS, if home sits under /private/var or /private/tmp, also test
		// the /tmp alias when applicable.
		if runtime.GOOS == "darwin" {
			if rest, ok := strings.CutPrefix(realHome, "/private/tmp/"); ok {
				out = append(out, filepath.Join("/tmp", rest, rel))
			}
		}
		return out
	}

	for iter := 0; iter < 250; iter++ {
		grantRel := candidates[rng.Intn(len(candidates))]
		targetRel := candidates[rng.Intn(len(candidates))]
		grantAccess := accesses[rng.Intn(len(accesses))]
		reqAccess := accesses[rng.Intn(len(accesses))]
		tree := rng.Intn(2) == 0

		grantSpellings := spellings(grantRel)
		targetSpellings := spellings(targetRel)

		baseGrant := Path{Path: grantSpellings[0], Access: grantAccess, Tree: tree}
		want := Covers(baseGrant, targetSpellings[0], reqAccess)

		// All equivalent spellings of both grant and target must yield the same verdict.
		for _, gs := range grantSpellings {
			g := Path{Path: gs, Access: grantAccess, Tree: tree}
			for _, ts := range targetSpellings {
				if got := Covers(g, ts, reqAccess); got != want {
					t.Fatalf("iter %d: spelling disagreement: grant=%+v target=%q req=%s got=%v want=%v",
						iter, g, ts, reqAccess, got, want)
				}
			}
		}

		// Case-variant spelling of the target: must match iff the volume folds case
		// (when the base target was covered) or never match when the base wasn't.
		flippedRel := flipCase(targetRel)
		if flippedRel != targetRel {
			flippedTarget := filepath.Join(realHome, flippedRel)
			gotFlipped := Covers(baseGrant, flippedTarget, reqAccess)
			// If the flipped path only differs in an existing ancestor on a folding volume,
			// Canonical already resolves it; if it differs in a missing tail, confine.FoldsCase
			// decides. Either way, when folds==true the verdict must equal want; when folds==false
			// a different-case path cannot match unless the difference is strictly below a
			// matching tree grant's root with identical prefix case.
			if folds {
				if gotFlipped != want {
					t.Fatalf("iter %d: folding volume case variant disagreed: grant=%+v target=%q flipped=%q req=%s got=%v want=%v",
						iter, baseGrant, targetRel, flippedRel, reqAccess, gotFlipped, want)
				}
			} else if want {
				// On a case-sensitive volume, flipping the case of the entire relative path
				// changes the first component's case, so neither PathEqual nor PathAtOrUnder
				// can match grantRel (every candidate starts with an uppercase ASCII letter).
				if gotFlipped {
					t.Fatalf("iter %d: case-sensitive volume matched flipped case: grant=%+v target=%q flipped=%q req=%s",
						iter, baseGrant, targetRel, flippedRel, reqAccess)
				}
			}
		}
	}

	// Also explicitly check /tmp <-> /private/tmp on macOS with a missing path.
	if runtime.GOOS == "darwin" {
		g := Path{Path: "/tmp/pw-ua01-nonexistent-dir", Access: AccessWrite, Tree: true}
		if !Covers(g, "/private/tmp/pw-ua01-nonexistent-dir/file.txt", AccessWrite) {
			t.Fatal("expected /tmp tree grant to cover /private/tmp missing descendant")
		}
		if !Covers(g, "/private/tmp/pw-ua01-nonexistent-dir/file.txt", AccessRead) {
			t.Fatal("expected write grant to cover read")
		}
		readOnly := Path{Path: "/private/tmp/pw-ua01-nonexistent-dir", Access: AccessRead, Tree: true}
		if Covers(readOnly, "/tmp/pw-ua01-nonexistent-dir/file.txt", AccessWrite) {
			t.Fatal("read grant must not cover write")
		}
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
