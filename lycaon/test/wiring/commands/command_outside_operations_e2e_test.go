package commands

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// fileOperation is one command the host performs itself. DEST stands for the
// folder it works in, and seed prepares that folder before it runs.
type fileOperation struct {
	name, command string
	seed          func(t *testing.T, dest string)
}

func seedFolder(name string) func(*testing.T, string) {
	return func(t *testing.T, dest string) {
		t.Helper()
		testutil.FailErr(t, "seed destination folder", os.MkdirAll(filepath.Join(dest, name), 0o755))
	}
}

// creatingOperations make a new entry of either kind, by every command that
// can, at a path that is missing and inside a folder that exists.
var creatingOperations = []fileOperation{
	{name: "mkdir", command: "mkdir DEST/new"},
	{name: "mkdir parents", command: "mkdir -p DEST/new/below"},
	{name: "touch", command: "touch DEST/new"},
	{name: "tee", command: "cat notes.txt | tee DEST/new"},
	{name: "link", command: "ln -s notes.txt DEST/new"},
	{name: "cp file", command: "cp notes.txt DEST/new"},
	{name: "cp file keeping existing ones", command: "cp -n notes.txt DEST/new"},
	{name: "cp file into a folder", command: "cp notes.txt DEST/there", seed: seedFolder("there")},
	{name: "cp folder", command: "cp -r tree DEST/new"},
	{name: "cp folder into a folder", command: "cp -r tree DEST/there", seed: seedFolder("there")},
	{name: "mv file", command: "mv notes.txt DEST/new"},
	{name: "mv file keeping existing ones", command: "mv -n notes.txt DEST/new"},
	{name: "mv folder", command: "mv tree DEST/new"},
	{name: "mv folder into a folder", command: "mv tree DEST/there", seed: seedFolder("there")},
	{name: "tar create", command: "tar -c -f DEST/new.tar tree"},
	{name: "tar extract", command: "tar -c -f in.tar tree; tar -x -f in.tar -C DEST/there", seed: seedFolder("there")},
	{name: "zip", command: "zip -q -r DEST/new.zip tree"},
	{name: "unzip", command: "zip -q -r in.zip tree; unzip -q in.zip -d DEST/new"},
	{name: "git init", command: "git init -q DEST/new"},
}

// An outside operation does what the same operation does inside the project,
// whichever answer the person gives, and the person is asked once.
func TestApprovedOutsideOperationsActAsInsideTheProject(t *testing.T) {
	p := newProgramHost(t)
	run := func(t *testing.T, op fileOperation, dest string, answer string) (outcome command.ProgramOutcome, cards int, entries map[string]string) {
		t.Helper()
		s := p.program(t, strings.ReplaceAll(op.command, "DEST", dest), "")
		if !filepath.IsAbs(dest) {
			dest = filepath.Join(s.dir, dest)
			testutil.FailErr(t, "create inside folder", os.Mkdir(dest, 0o755))
		}
		testutil.FailErr(t, "seed tree", os.MkdirAll(filepath.Join(s.dir, "tree", "below"), 0o755))
		testutil.FailErr(t, "seed tree file", os.WriteFile(filepath.Join(s.dir, "tree", "a.txt"), []byte("a\n"), 0o644))
		testutil.FailErr(t, "seed nested file", os.WriteFile(filepath.Join(s.dir, "tree", "below", "b.txt"), []byte("b\n"), 0o644))
		if op.seed != nil {
			op.seed(t, dest)
		}
		raised := runCommandAnswering(t, s, func(int, wire.CheckpointEvent) string { return answer })
		return s.outcome(t, "program-1"), len(raised), entriesBelow(t, dest)
	}
	for _, op := range creatingOperations {
		t.Run(op.name, func(t *testing.T) {
			want, _, wantEntries := run(t, op, "inside", "recommended")
			if want.Status != 0 {
				t.Fatalf("the operation fails inside the project: %+v", want)
			}
			for _, answer := range []string{"once", "recommended", "recommended/folder"} {
				t.Run(answer, func(t *testing.T) {
					got, cards, entries := run(t, op, outsideCommandFolder(t), answer)
					if got.Status != want.Status || !maps.Equal(entries, wantEntries) {
						t.Fatalf("%d approval cards, status %d, entries %v; want %d %v; stderr %q", cards, got.Status, entries, want.Status, wantEntries, got.Stderr)
					}
					if cards != 1 {
						t.Fatalf("approval cards = %d, want 1", cards)
					}
				})
			}
		})
	}
}

// entriesBelow lists each entry below dir with its kind and a file's contents,
// leaving out the insides of a repository's own folder and of archives, whose
// bytes carry times.
func entriesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	testutil.FailErr(t, "list entries", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			entries[rel] = "folder"
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
		case entry.Type().IsRegular():
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entries[rel] = string(raw)
			if ext := filepath.Ext(path); ext == ".tar" || ext == ".zip" {
				entries[rel] = "archive"
			}
		default:
			entries[rel] = entry.Type().String()
		}
		return nil
	}))
	return entries
}
