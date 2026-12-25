//go:build darwin || linux

package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// writeListingTree writes a tree of ignored, hidden, linked and unreadable
// entries, and reports whether one folder refuses to be listed.
func writeListingTree(t *testing.T, root string) (denied bool) {
	t.Helper()
	for rel, body := range map[string]string{
		".gitignore":            "ignored.go\n!kept.go\nbuild_ignored/\n",
		".hidden.go":            "package hidden\n",
		"ignored.go":            "package main\n",
		"kept.go":               "package main\n",
		"build_ignored/skip.go": "package skip\n",
		"a-b/x.go":              "package a\n",
		"a.b/x.go":              "package b\n",
		"a_b/x.go":              "package c\n",
		"dir.go/nested.go":      "package dirgo\n",
		"demo.c":                "int demo(void) { return 1; }\n",
		"demo.py":               "demo = 1\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "make folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	for name, target := range map[string]string{"link_to_demo.c": "demo.c", "link_to_dir": "a-b", "broken_link": "absent", "loop_link": "."} {
		testutil.FailErr(t, "link "+name, os.Symlink(target, filepath.Join(root, name)))
	}
	if os.Geteuid() == 0 {
		return false // the superuser lists every folder
	}
	folder := filepath.Join(root, "denied_dir")
	testutil.FailErr(t, "make denied_dir", os.Mkdir(folder, 0o000))
	t.Cleanup(func() { _ = os.Chmod(folder, 0o700) }) // #nosec G302 -- lets the cleanup remove it
	return true
}

func listingOutcome(tb testing.TB, f *perfFixture, program string) command.ProgramOutcome {
	tb.Helper()
	raw, err := f.Call(tb, context.Background(), program)
	testutil.FailErr(tb, program, err)
	var out command.ProgramOutcome
	testutil.FailErr(tb, "decode "+program, json.Unmarshal([]byte(raw), &out))
	return out
}

func TestFileListingFollowsIgnoreRulesAndReportsUnreadableFolders(t *testing.T) {
	f := newPerfFixture(t, nil)
	denied := writeListingTree(t, f.Dir)

	for _, tc := range []struct {
		program      string
		status       int
		deniedStatus int
		has, lacks   []string
		empty        bool
	}{
		{program: "rg --files", deniedStatus: 2, has: []string{"kept.go", "a-b/x.go", "dir.go/nested.go", "demo.c"}, lacks: []string{"ignored.go", ".hidden.go", "build_ignored/skip.go", "link_to_demo.c"}},
		{program: "rg --files -g '*.go'", deniedStatus: 2, has: []string{"kept.go", "a-b/x.go", "a.b/x.go", "a_b/x.go", "dir.go/nested.go"}, lacks: []string{"demo.c", "ignored.go", ".hidden.go"}},
		{program: "rg --files -g '!*.c'", deniedStatus: 2, has: []string{"kept.go", "demo.py"}, lacks: []string{"demo.c"}},
		{program: "rg --files -g '*.go' a-b", has: []string{"a-b/x.go"}},
		{program: "rg --files -g '*zzz_nomatch*' a-b", status: 1, empty: true},
		{program: "find .", deniedStatus: 1, has: []string{".", "./kept.go", "./.hidden.go", "./ignored.go", "./dir.go", "./link_to_demo.c"}},
		{program: "find . -type f", deniedStatus: 1, has: []string{"./kept.go", "./dir.go/nested.go", "./demo.c"}, lacks: []string{"./link_to_demo.c", "./dir.go"}},
		{program: "find . -type d", deniedStatus: 1, has: []string{".", "./dir.go", "./a-b"}, lacks: []string{"./kept.go", "./link_to_dir"}},
		{program: "find a-b -name '*zzz_nomatch*'", empty: true},
	} {
		t.Run(tc.program, func(t *testing.T) {
			out := listingOutcome(t, f, tc.program)
			status, unreadable := tc.status, denied && tc.deniedStatus != 0
			if unreadable {
				status = tc.deniedStatus
			}
			if out.Status != status || unreadable != strings.Contains(out.Stderr, "denied_dir") {
				t.Fatalf("status = %d, want %d; stderr %q", out.Status, status, out.Stderr)
			}
			lines := map[string]bool{}
			for line := range strings.Lines(out.Stdout) {
				lines[strings.TrimSuffix(line, "\n")] = true
			}
			if tc.empty != (len(lines) == 0) {
				t.Fatalf("stdout = %q", out.Stdout)
			}
			for _, path := range tc.has {
				if !lines[path] {
					t.Fatalf("%s is missing from %q", path, out.Stdout)
				}
			}
			for _, path := range tc.lacks {
				if lines[path] {
					t.Fatalf("%s is listed in %q", path, out.Stdout)
				}
			}
		})
	}
}

func TestRedirectedListingKeepsNamesThatAreNotUTF8(t *testing.T) {
	if runtime.GOOS != "linux" {
		return // APFS holds only UTF-8 names
	}
	f := newPerfFixture(t, nil)
	name := "bad_\xff\xfe.txt"
	folder := filepath.Join(f.Dir, "names")
	testutil.FailErr(t, "make folder", os.Mkdir(folder, 0o750))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(folder, name), []byte("x\n"), 0o600))
	if out := listingOutcome(t, f, "rg --files names > listed"); out.Status != 0 {
		t.Fatalf("status = %d, stderr %q", out.Status, out.Stderr)
	}
	got, err := os.ReadFile(filepath.Join(f.Dir, "listed"))
	testutil.FailErr(t, "read listing", err)
	if want := "names/" + name + "\n"; string(got) != want {
		t.Fatalf("listing = %q, want %q", got, want)
	}
}

// BenchmarkFileListing times listings of a large tree with and without the
// file index, each against its expected number of lines.
func BenchmarkFileListing(b *testing.B) {
	b.Setenv("LYCAON_CONFIG_DIR", b.TempDir())
	const perDir = 100
	for _, dirs := range []int{100, 1000} {
		for _, indexed := range []bool{false, true} {
			b.Run(fmt.Sprintf("files=%dk/indexed=%v", dirs*perDir/1000, indexed), func(b *testing.B) {
				var catalog *sourcecatalog.Catalog
				if indexed {
					catalog = sourcecatalog.New()
				}
				f := newPerfFixture(b, catalog)
				for d := range dirs {
					folder := filepath.Join(f.Dir, "tree", fmt.Sprintf("d%04d", d))
					testutil.FailErr(b, "make folder", os.MkdirAll(folder, 0o750))
					for i := range perDir {
						name := fmt.Sprintf("%s_f%06d.go", [2]string{"half", "rest"}[i%2], d*perDir+i)
						if i == 1 && d%(dirs/10) == 0 {
							name = fmt.Sprintf("crossbar_target_%04d.go", d)
						}
						testutil.FailErr(b, "write file", os.WriteFile(filepath.Join(folder, name), []byte("package p\n"), 0o600))
					}
				}
				if indexed {
					root := sourcecatalog.Root{ID: "r1", Path: f.Dir}
					testutil.WaitFor(b, "complete file index", func() bool {
						reader, status, err := catalog.Trees.OpenIndex(b.Context(), testdbseed.DefaultProjectID, root, 0)
						testutil.FailErr(b, "open file index", err)
						if reader != nil {
							testutil.FailErr(b, "close file index", reader.Close())
						}
						return reader != nil && status.Complete
					})
				}
				for _, shape := range []struct {
					program string
					lines   int
				}{
					{"rg --files -g '*crossbar_target*' tree", 10},
					{"rg --files -g '*zzz_nomatch*' tree", 0},
					{"rg --files -g '*half_*' tree", dirs * perDir / 2},
					{"find tree -name '*crossbar_target*'", 10},
					{"find tree -type f -name '*crossbar_target*'", 10},
				} {
					b.Run(shape.program, func(b *testing.B) {
						f.run(b, shape.program+" > listed")
						listed, err := os.ReadFile(filepath.Join(f.Dir, "listed"))
						testutil.FailErr(b, "read listing", err)
						testutil.FailErr(b, "remove listing", os.Remove(filepath.Join(f.Dir, "listed")))
						if got := bytes.Count(listed, []byte("\n")); got != shape.lines {
							b.Fatalf("listed %d lines, want %d", got, shape.lines)
						}
						b.ReportAllocs()
						for b.Loop() {
							f.run(b, shape.program)
						}
					})
				}
			})
		}
	}
}
