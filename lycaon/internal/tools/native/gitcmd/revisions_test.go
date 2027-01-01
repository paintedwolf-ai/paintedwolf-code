package gitcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// A read whose revisions are pinned prints what Git prints for the form as
// written, and prints the same after every branch has moved on.
func TestPinnedReadsOutliveMovingRevisions(t *testing.T) {
	t.Parallel()
	owners, err := NewOwners(git.NewManager())
	testutil.FailErr(t, "git owners", err)
	forms := []string{
		"log", "log -p", "log --all --name-only", "log side", "log main..side", "log ..side -p", "log main...side", "log ^main side", "log side^!",
		"log -n 1 --format=%s", "log --since=2000-01-01", "log --until 2100-01-01 --stat", "log -p notes.txt", "log side -- notes.txt", "log --author main",
		"show", "show side", "show --stat side", "show side:notes.txt", "show side:data", "show v1", "show annotated", "show nested", "show marked", "show kept", "show -- notes.txt",
		"diff main side", "diff main..side", "diff main...side -- notes.txt", "diff main:notes.txt side:notes.txt", "diff notes.txt",
		"blame notes.txt", "blame side -- notes.txt", "blame side notes.txt", "shortlog HEAD", "shortlog main..side",
		"ls-tree side", "ls-tree side main", "ls-tree -r side:data", "cat-file -p side", "cat-file -p side:notes.txt", "cat-file -t kept",
	}
	covered := map[string]bool{}
	for _, form := range forms {
		words := strings.Fields(form)
		covered["git "+words[0]] = true
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gittest.Init(t, dir)
			commit := func(name, content string) {
				testutil.FailErr(t, "make the folder", os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755))
				testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
				gittest.CommitAll(t, dir, "change "+name)
			}
			commit("notes.txt", "one\n")
			commit("data/a.txt", "a\n")
			gittest.Run(t, dir, "branch", "-M", "main")
			gittest.Run(t, dir, "tag", "-a", "v1", "-m", "first")
			gittest.Run(t, dir, "tag", "-a", "annotated", "-m", "first paragraph\n\nsecond", "HEAD:data")
			gittest.Run(t, dir, "tag", "-a", "nested", "-m", "another annotation", "annotated")
			gittest.Run(t, dir, "tag", "-a", "marked", "-m", "a file", "HEAD:notes.txt")
			gittest.Run(t, dir, "checkout", "-q", "-b", "side")
			commit("notes.txt", "one\ntwo\n")
			gittest.Run(t, dir, "update-ref", "refs/tags/kept", strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "side:notes.txt")))
			gittest.Run(t, dir, "checkout", "-q", "main")
			commit("data/b.txt", "b\n")

			spec, served := owners.specs["git "+words[0]]
			if !served {
				t.Fatalf("no command %q", words[0])
			}
			prepared := Prepared{command: &command{spec: spec, args: words}}
			read, err := prepared.pin(t.Context(), dir)
			testutil.FailErr(t, "pin the revisions", err)
			run := func() string {
				if len(read.treeLabels) == 0 {
					return gittest.Run(t, dir, read.args...)
				}
				var out strings.Builder
				diagnostics, status, err := prepared.read(t.Context(), dir, dir, read, nil, &out)
				if err != nil || status != 0 {
					t.Fatalf("read %q: %s, status %d, error %v", read.args, diagnostics, status, err)
				}
				return out.String()
			}
			before := gittest.Run(t, dir, words...)
			if after := run(); after != before {
				t.Fatalf("%q printed:\n%s\nGit prints:\n%s", read.args, after, before)
			}
			for _, branch := range []string{"main", "side"} {
				gittest.Run(t, dir, "update-ref", "refs/heads/"+branch, strings.TrimSpace(gittest.Run(t, dir, "commit-tree", "-p", branch, "-m", "moved", "v1^{tree}")))
			}
			gittest.Run(t, dir, "tag", "-f", "annotated", "side:data")
			gittest.Run(t, dir, "tag", "-f", "marked", "side:notes.txt")
			gittest.Run(t, dir, "tag", "-f", "kept", "v1:notes.txt")
			gittest.Run(t, dir, "tag", "-f", "v1", "side")
			if after := run(); after != before {
				t.Fatalf("%q changed with the branches:\n%s\nbefore:\n%s", read.args, after, before)
			}
		})
	}
	for name := range showsFiles {
		if !covered[name] {
			t.Errorf("no form of %s is tested", name)
		}
	}
}

func TestListedNamesFailsClosedOnMalformedRecords(t *testing.T) {
	got, err := listedNames("show", "tag v1\n\nnote\n\x00\x00\n\nheld.txt\x00beside.txt\x00")
	if err != nil || len(got) != 2 || got[0] != "\nheld.txt" || got[1] != "beside.txt" {
		t.Fatalf("valid show with tag = (%q, %v), want [\nheld.txt beside.txt]", got, err)
	}
	got, err = listedNames("status", " M \nheld.txt\x00?? beside.txt\x00")
	if err != nil || len(got) != 2 || got[0] != "\nheld.txt" || got[1] != "beside.txt" {
		t.Fatalf("valid status = (%q, %v), want [\nheld.txt beside.txt]", got, err)
	}
	for _, tc := range []struct {
		name, subcommand, raw string
	}{
		{"log record before header", "log", "held.txt\x00"},
		{"show non-tag before header", "show", "commit abc\n\x00\x00\nheld.txt\x00"},
		{"log missing separator newline", "log", "\x00\x00held.txt\x00"},
		{"show empty filename after newline", "show", "\x00\x00\n\x00"},
		{"status short record", "status", " M \x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if names, err := listedNames(tc.subcommand, tc.raw); err == nil {
				t.Fatalf("listedNames(%q, %q) = %q, want error", tc.subcommand, tc.raw, names)
			}
		})
	}
}
