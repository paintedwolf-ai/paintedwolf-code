package search

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func caseSensitiveDir(t *testing.T, dir string) bool {
	t.Helper()
	upper := filepath.Join(dir, ".pw_case_probe_A")
	lower := filepath.Join(dir, ".pw_case_probe_a")
	testutil.FailErr(t, "write upper probe", os.WriteFile(upper, []byte("u"), 0o600))
	t.Cleanup(func() { _ = os.Remove(upper); _ = os.Remove(lower) })
	_, err := os.Stat(lower)
	return os.IsNotExist(err)
}

func rgIglobFixtureTree(caseSensitive bool) map[string]string {
	tree := map[string]string{
		".git/HEAD":           "ref: refs/heads/main\n",
		".gitignore":          "ignored.MD\nignored_dir/\n",
		"README.MD":           "Alpha\n",
		"foo.GO":              "Alpha\n",
		"Notes.Txt":           "Alpha\nalpha\n",
		".hidden.MD":          "Alpha\n",
		".hiddendir/deep.MD":  "Alpha\n",
		"ignored.MD":          "Alpha\n",
		"ignored_dir/skip.MD": "Alpha\n",
		"sub/Deep.MD":         "Alpha\nalpha\n",
		"sub/keep.md":         "Alpha\n",
		"sub/skip.md":         "alpha\n",
		"sub/deep/Nested.MD":  "Alpha\n",
		"sub/deep/other.txt":  "Alpha\n",
	}
	if caseSensitive {
		tree["readme.md"] = "alpha\n"
	}
	return tree
}

func TestRgIglobAndGlobCaseInsensitive(t *testing.T) {
	h := newHarness(t, nil)
	cs := caseSensitiveDir(t, h.root)
	h = newHarness(t, rgIglobFixtureTree(cs))

	wantSorted := func(name string, got run, wantLines []string, wantStatus int) {
		t.Helper()
		if got.err != nil {
			t.Fatalf("%s: unexpected error %v", name, got.err)
		}
		if got.result.Status != wantStatus {
			t.Fatalf("%s: status = %d, want %d (stdout=%q stderr=%q)", name, got.result.Status, wantStatus, got.stdout, got.stderr)
		}
		gotLines := strings.Split(strings.TrimSuffix(got.stdout, "\n"), "\n")
		if got.stdout == "" {
			gotLines = nil
		}
		slices.Sort(gotLines)
		sortedWant := append([]string(nil), wantLines...)
		slices.Sort(sortedWant)
		if !slices.Equal(gotLines, sortedWant) {
			t.Fatalf("%s: lines = %v, want %v", name, gotLines, sortedWant)
		}
	}

	allVisibleMD := []string{".hidden.MD", "README.MD", "ignored.MD", "sub/Deep.MD", "sub/deep/Nested.MD", "sub/keep.md", "sub/skip.md"}
	if cs {
		allVisibleMD = append(allVisibleMD, "readme.md")
	}

	// --iglob GLOB and --iglob=GLOB
	wantSorted("iglob space", h.exec("", "rg", "--files", "--iglob", "*.md"), allVisibleMD, 0)
	wantSorted("iglob equals", h.exec("", "rg", "--files", "--iglob=*.md"), allVisibleMD, 0)

	// --glob-case-insensitive before and after -g/--glob
	wantSorted("glob-ci before -g", h.exec("", "rg", "--files", "--glob-case-insensitive", "-g", "*.md"), allVisibleMD, 0)
	wantSorted("glob-ci after -g", h.exec("", "rg", "--files", "-g", "*.md", "--glob-case-insensitive"), allVisibleMD, 0)

	// --no-glob-case-insensitive overrides --glob-case-insensitive for -g/--glob, never for --iglob
	lowerOnlyMD := []string{"sub/keep.md", "sub/skip.md"}
	if cs {
		lowerOnlyMD = append(lowerOnlyMD, "readme.md")
	}
	wantSorted("glob-ci then no-glob-ci", h.exec("", "rg", "--files", "--glob-case-insensitive", "--glob=*.md", "--no-glob-case-insensitive"), lowerOnlyMD, 0)
	wantSorted("no-glob-ci does not affect iglob", h.exec("", "rg", "--files", "--iglob", "*.md", "--no-glob-case-insensitive"), allVisibleMD, 0)

	// Precedence: repeated -g/--glob and --iglob, positive and ! exclusions
	readmeOnly := []string{"README.MD"}
	if cs {
		readmeOnly = append(readmeOnly, "readme.md")
	}
	wantSorted("iglob exclude then include", h.exec("", "rg", "--files", "--iglob", "!*.md", "--iglob", "readme.md"), readmeOnly, 0)
	wantSorted("iglob overrides -g regardless of flag order", h.exec("", "rg", "--files", "--iglob", "*.md", "-g", "!sub/*"), func() []string {
		// sub/deep matches -g !sub/* and is pruned before visiting sub/deep/Nested.MD.
		out := []string{".hidden.MD", "README.MD", "ignored.MD", "sub/Deep.MD", "sub/keep.md", "sub/skip.md"}
		if cs {
			out = append(out, "readme.md")
		}
		return out
	}(), 0)
	wantSorted("iglob exclude overrides -g include", h.exec("", "rg", "--files", "-g", "*.md", "--iglob", "!sub/*"), func() []string {
		if cs {
			return []string{"readme.md"}
		}
		return nil
	}(), func() int {
		if cs {
			return 0
		}
		return 1
	}())
	wantSorted("exclude subdir then re-include file", h.exec("", "rg", "--files", "--iglob", "!sub/*", "--iglob", "sub/keep.md"), []string{"sub/keep.md"}, 0)
	wantSorted("dir-only exclusion prunes nested dir", h.exec("", "rg", "--files", "--iglob", "!SUB/DEEP/"), func() []string {
		out := []string{"Notes.Txt", "README.MD", "foo.GO", "sub/Deep.MD", "sub/keep.md", "sub/skip.md"}
		if cs {
			out = append(out, "readme.md")
		}
		return out
	}(), 0)
	wantSorted("brace alternatives iglob *.{md,go}", h.exec("", "rg", "--files", "--iglob", "*.{md,go}"), append(append([]string(nil), allVisibleMD...), "foo.GO"), 0)
	wantSorted("brace trailing empty iglob *.{md,}", h.exec("", "rg", "--files", "--iglob", "*.{md,}"), allVisibleMD, 0)
	wantSorted("mixed -g and --iglob brace overrides", h.exec("", "rg", "--files", "-g", "*.{md,go}", "--glob-case-insensitive", "--iglob", "!*.GO", "--iglob", "!sub/*"), func() []string {
		out := []string{".hidden.MD", "README.MD", "ignored.MD"}
		if cs {
			out = append(out, "readme.md")
		}
		return out
	}(), 0)
	wantSorted("nested anchored iglob", h.exec("", "rg", "--files", "--iglob", "SUB/DEEP/*.md"), []string{"sub/deep/Nested.MD"}, 0)
	wantSorted("globstar iglob", h.exec("", "rg", "--files", "--iglob", "**/deep/*.md"), []string{"sub/deep/Nested.MD"}, 0)

	if cs {
		// On a case-sensitive filesystem, README.MD ("Alpha") and readme.md ("alpha")
		// coexist in the same directory and keep independent case-sensitive content matching.
		wantSorted("cs: -g include then -g case-sensitive exclude", h.exec("", "rg", "--files", "-g", "*.md", "-g", "!readme.md"),
			[]string{"sub/keep.md", "sub/skip.md"}, 0)
		wantSorted("cs: iglob overrides -g !readme.md", h.exec("", "rg", "--files", "--iglob", "*.md", "-g", "!readme.md"),
			allVisibleMD, 0)
		wantSorted("cs: iglob matches both names, content Alpha stays case-sensitive", h.exec("", "rg", "-l", "--iglob", "readme.md", "Alpha"),
			[]string{"README.MD"}, 0)
		wantSorted("cs: iglob matches both names, content alpha stays case-sensitive", h.exec("", "rg", "-l", "--iglob", "readme.md", "alpha"),
			[]string{"readme.md"}, 0)
	}

	// Mixed-case filenames with independently case-sensitive content in -l mode
	wantSorted("mixed-case filenames with case-sensitive Alpha", h.exec("", "rg", "-l", "--iglob", "*.md", "Alpha"),
		[]string{".hidden.MD", "README.MD", "ignored.MD", "sub/Deep.MD", "sub/deep/Nested.MD", "sub/keep.md"}, 0)
	wantSorted("mixed-case filenames with case-sensitive alpha", h.exec("", "rg", "-l", "--iglob", "*.md", "alpha"), func() []string {
		out := []string{"sub/Deep.MD", "sub/skip.md"}
		if cs {
			out = append(out, "readme.md")
		}
		return out
	}(), 0)

	// Interaction with --hidden, --no-ignore, -u, -uu
	withHiddenDir := append(append([]string(nil), allVisibleMD...), ".hiddendir/deep.MD")
	wantSorted("iglob with --hidden", h.exec("", "rg", "--files", "--hidden", "--iglob", "*.md"), withHiddenDir, 0)
	withIgnoredDir := append(append([]string(nil), allVisibleMD...), "ignored_dir/skip.MD")
	wantSorted("iglob with --no-ignore", h.exec("", "rg", "--files", "--no-ignore", "--iglob", "*.md"), withIgnoredDir, 0)
	wantSorted("iglob with -u", h.exec("", "rg", "--files", "-u", "--iglob", "*.md"), withIgnoredDir, 0)
	withBothDirs := append(append([]string(nil), withHiddenDir...), "ignored_dir/skip.MD")
	wantSorted("iglob with -uu", h.exec("", "rg", "--files", "-uu", "--iglob", "*.md"), withBothDirs, 0)

	// No-match status for --files and search
	noFiles := h.exec("", "rg", "--files", "--iglob", "*.rs")
	wantSorted("files no match status 1", noFiles, nil, 1)
	if !noFiles.result.Complete || !noFiles.result.PublicationEligible {
		t.Fatalf("no-match --files should settle cleanly: %+v", noFiles.result)
	}
	wantSorted("search no match status 1", h.exec("", "rg", "-l", "--iglob", "*.md", "NOMATCH_TOKEN"), nil, 1)

	// Invalid pattern diagnostics (unclosed class, unclosed/unopened braces, bounds)
	for _, argv := range [][]string{
		{"rg", "--files", "--iglob", "[unclosed"},
		{"rg", "--files", "--iglob=[unclosed"},
		{"rg", "--glob-case-insensitive", "-g", "[unclosed", "Alpha"},
		{"rg", "--files", "--iglob", "*.{md,go"},
		{"rg", "--files", "--iglob", "*.md,go}"},
		{"rg", "--files", "--iglob", "{{{{{{{{{a,b}}}}}}}}}"},
		{"rg", "--files", "--iglob", "{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}"},
	} {
		r := h.exec("", argv...)
		if r.err != nil || r.result.Status != 2 || r.result.PublicationEligible || r.stdout != "" || r.stderr == "" {
			t.Fatalf("%v: expected status 2 diagnostic, got err=%v result=%+v stdout=%q stderr=%q", argv, r.err, r.result, r.stdout, r.stderr)
		}
	}

	// Escaped braces, character-class braces, and empty brace groups stay valid.
	wantSorted("escaped braces", h.exec("", "rg", "--files", "--iglob", `a\{b,c\}`), nil, 1)
	wantSorted("class brace", h.exec("", "rg", "--files", "--iglob", `a[{]b`), nil, 1)
	wantSorted("empty brace group", h.exec("", "rg", "--files", "--iglob", `README.{,}.md`), []string{"README..md"}[:0], 1)

	// Help lists all newly declared glob forms
	help := h.exec("", "rg", "-h")
	if help.err != nil || help.result.Status != 0 {
		t.Fatalf("rg -h: %+v %v", help.result, help.err)
	}
	for _, flag := range []string{"--iglob", "--glob-case-insensitive", "--no-glob-case-insensitive"} {
		if !strings.Contains(help.stdout, flag) {
			t.Fatalf("rg -h missing %s:\n%s", flag, help.stdout)
		}
	}
}

func TestRgIglobDifferentialAgainstRipgrep(t *testing.T) {
	rgPath, err := lookReferencePath("rg")
	if err != nil {
		t.Skip("ripgrep (rg) is not installed on this host")
	}
	ref := reference{name: "ripgrep", path: rgPath, kind: "rg"}

	h := newHarness(t, nil)
	cs := caseSensitiveDir(t, h.root)
	h = newHarness(t, rgIglobFixtureTree(cs))

	cases := [][]string{
		{"rg", "--files", "--iglob", "*.md"},
		{"rg", "--files", "--iglob=*.md"},
		{"rg", "--files", "--glob-case-insensitive", "-g", "*.md"},
		{"rg", "--files", "-g", "*.md", "--glob-case-insensitive"},
		{"rg", "--files", "--glob-case-insensitive", "--glob=*.md", "--no-glob-case-insensitive"},
		{"rg", "--files", "--iglob", "*.md", "--no-glob-case-insensitive"},
		{"rg", "--files", "--iglob", "!*.md", "--iglob", "readme.md"},
		{"rg", "--files", "--iglob", "*.md", "-g", "!sub/*"},
		{"rg", "--files", "--iglob", "!sub/*", "--iglob", "sub/keep.md"},
		{"rg", "--files", "--iglob", "!SUB/DEEP/"},
		{"rg", "--files", "--iglob", "*.{md,go}"},
		{"rg", "--files", "--iglob", "*.{md,}"},
		{"rg", "--files", "--iglob", "!*.{md,go}"},
		{"rg", "--files", "--iglob", "*.{md,go}", "-g", "!*.GO"},
		{"rg", "--files", "-g", "!*.md", "--iglob", "*.{md,go}"},
		{"rg", "--files", "--iglob", "*.md", "-g", "!sub/*", "--iglob", "sub/keep.md"},
		{"rg", "--files", "--iglob", "SUB/DEEP/*.md"},
		{"rg", "--files", "--iglob", "**/deep/*.md"},
		{"rg", "--files", "--hidden", "--iglob", "*.md"},
		{"rg", "--files", "--no-ignore", "--iglob", "*.md"},
		{"rg", "--files", "-uu", "--iglob", "*.md"},
		{"rg", "--files", "--iglob", "*.rs"},
		{"rg", "-l", "--iglob", "*.md", "Alpha"},
		{"rg", "-l", "--iglob", "*.md", "alpha"},
		{"rg", "-l", "--iglob", "*.md", "NOMATCH_TOKEN"},
	}
	if cs {
		cases = append(cases,
			[]string{"rg", "--files", "--iglob", "*.md", "-g", "!readme.md"},
			[]string{"rg", "-l", "--iglob", "readme.md", "Alpha"},
			[]string{"rg", "-l", "--iglob", "readme.md", "alpha"},
		)
	}

	for _, argv := range cases {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			native := h.exec("", argv...)
			if native.err != nil {
				t.Fatalf("native %v: unexpected err %v", argv, native.err)
			}
			refOut, refStatus := runReference(t, ref, h.root, argv[1:])
			if native.result.Status != refStatus {
				t.Fatalf("%v: native status %d != ripgrep status %d", argv, native.result.Status, refStatus)
			}
			if sortedLines(native.stdout) != sortedLines(refOut) {
				t.Fatalf("%v:\nnative:\n%s\nripgrep:\n%s", argv, sortedLines(native.stdout), sortedLines(refOut))
			}
		})
	}

	// Invalid globs exit with status 2 and stderr diagnostic in both ripgrep and native rg.
	for _, badGlob := range []string{"[unclosed", "*.{md,go", "*.md,go}"} {
		_, refStatus := runReference(t, ref, h.root, []string{"--files", "--iglob", badGlob})
		if refStatus != 2 {
			t.Fatalf("ripgrep invalid iglob %q status = %d, want 2", badGlob, refStatus)
		}
		nativeInvalid := h.exec("", "rg", "--files", "--iglob", badGlob)
		if nativeInvalid.err != nil || nativeInvalid.result.Status != refStatus || nativeInvalid.result.PublicationEligible || nativeInvalid.stderr == "" {
			t.Fatalf("native invalid iglob %q: err=%v result=%+v stderr=%q", badGlob, nativeInvalid.err, nativeInvalid.result, nativeInvalid.stderr)
		}
	}
}
