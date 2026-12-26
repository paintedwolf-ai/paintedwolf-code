//go:build !race

package toolhost

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every pair of edits is made around each distinct between-step and checked against every Git form
// and checkpoint capture. Runs without -race; TestWorkerFolderConcurrentCaptureAndGitReads covers
// concurrent capture and Git reads under the race detector.
func TestWorkerFolderStaysAsTheWorkerLeftIt(t *testing.T) {
	if testing.Short() {
		t.Skip("full edit matrix runs with -short=false")
	}
	for _, kind := range []string{"materialized", "mounted"} {
		t.Run(kind, func(t *testing.T) { verifyWorkerFolder(newWorkerFolder(t, kind == "mounted")) })
	}
}

type matrixRound struct {
	name    string
	step    string
	forms   []string
	commits bool
}

func verifyWorkerFolder(w *workerFolder) {
	t := w.t
	allEdits := slices.Sorted(maps.Keys(folderEdits))
	// Native git add refuses replacing a tracked file with a directory (unsupported_file_kind)
	// and dangling symlinks (GIT_PATH_DENIED); both remain tested in all non-commit rounds.
	commitEdits := slices.DeleteFunc(slices.Clone(allEdits), func(name string) bool {
		return name == "to directory" || name == "to link"
	})

	// Commit rounds run first while every other round directory is still clean in HEAD, so
	// w.committed() matches the whole folder without a clean-up commit between rounds.
	rounds := []matrixRound{
		{name: "round01", step: "capture", forms: []string{"commit"}, commits: true},
		{name: "round02", step: "commit", forms: []string{"status", "diff", "log", "commit", "capture"}, commits: true},
		{name: "round03", step: "capture", forms: []string{"capture", "status", "diff", "log"}},
		{name: "round04", step: "status", forms: []string{"status", "diff", "log", "capture"}},
		{name: "round05", step: "restore", forms: []string{"status", "diff", "log", "capture"}},
	}

	roundNames := make([]string, 0, len(rounds))
	for _, r := range rounds {
		roundNames = append(roundNames, r.name)
		edits := allEdits
		if r.commits {
			edits = commitEdits
		}
		dir := filepath.Join(w.root, r.name)
		testutil.FailErr(t, "create round", os.Mkdir(dir, 0o755))
		for first := range edits {
			for second := range edits {
				path := filepath.Join(dir, fmt.Sprintf("f%d%d", first, second))
				testutil.FailErr(t, "seed round file", os.WriteFile(path, []byte("seed\n"), 0o644))
			}
		}
	}
	w.run("git commit -q -m seed -- " + strings.Join(roundNames, " "))
	w.capture()

	round := ""
	commit := func(message string) {
		w.run("git add -A; git commit -q -m " + message + " -- " + round)
	}
	between := map[string]func(){
		"capture": w.capture,
		"status":  func() { w.run("git status --porcelain") },
		"commit":  func() { commit("between") },
		"restore": func() { w.run(`printf 'unwanted\n' > main.go; git restore main.go`) },
	}
	after := map[string]func(want map[string]folderEntry){
		"status": func(map[string]folderEntry) { w.run("git status --porcelain") },
		"diff":   func(map[string]folderEntry) { w.run("git diff --stat") },
		"log":    func(map[string]folderEntry) { w.run("git log --oneline -n 1") },
		"commit": func(want map[string]folderEntry) {
			commit("after")
			wantGit := make(map[string]folderEntry, len(want))
			for name, entry := range want {
				if entry.mode != fs.ModeSymlink {
					if entry.mode&0o100 != 0 {
						entry.mode = 0o755
					} else {
						entry.mode = 0o644
					}
				}
				wantGit[name] = entry
			}
			requireSameFolder(t, "commit", w.committed(), wantGit)
		},
		"capture": func(want map[string]folderEntry) {
			w.capture()
			requireSameFolder(t, "capture", w.captured(), want)
		},
	}

	for _, r := range rounds {
		round = r.name
		edits := allEdits
		if r.commits {
			edits = commitEdits
		}
		dir := filepath.Join(w.root, round)
		path := func(first, second int) string { return filepath.Join(dir, fmt.Sprintf("f%d%d", first, second)) }
		each := func(edit func(first, second int) error) {
			for first := range edits {
				for second := range edits {
					testutil.FailErr(t, "edit folder", edit(first, second))
				}
			}
		}
		each(func(first, second int) error { return folderEdits[edits[first]](path(first, second)) })
		between[r.step]()
		each(func(first, second int) error { return folderEdits[edits[second]](path(first, second)) })
		want := w.snapshot()
		for _, form := range r.forms {
			after[form](want)
			requireSameFolder(t, r.step+" then "+form, w.snapshot(), want)
		}
	}
}
