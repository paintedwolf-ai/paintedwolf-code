package toolhost

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func folderEntries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	testutil.FailErr(t, "list folder", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil {
			names = append(names, strings.TrimPrefix(path, dir)+" "+entry.Type().String())
		}
		return err
	}))
	return names
}

// A command that fails because a file or its folder is missing changes nothing
// in the worker's folder.
func TestFailedCommandsLeaveNothingInTheWorkerFolder(t *testing.T) {
	f := newWriteLegProgram(t, "job-nothing-left", nil)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.Dir, "main.txt"), []byte("text\n"), 0o644))
	before := folderEntries(t, f.Dir)
	for _, source := range []string{
		`sed -i '' 's|a|b|' public/analysis.txt`,
		`sed -i.bak 's|a|b|' public/analysis.txt`,
		`false > public/out.txt`,
		`printf text > public/deeper/out.txt`,
		`printf text >> public/out.txt`,
		`sort -o public/out.txt main.txt`,
		`printf text | tee public/out.txt`,
		`touch public/out.txt`,
		`cp main.txt public/out.txt`,
		`mv main.txt public/out.txt`,
		`ln -s main.txt public/out.txt`,
		`chmod 600 public/out.txt`,
		`rm public/out.txt`,
		`gzip public/out.txt`,
		`mkdir public/deeper`,
	} {
		outcome, _ := f.RunToCompletion(t, source)
		if outcome.Status == 0 && outcome.Refusal == nil {
			t.Errorf("%s: passed: %+v", source, outcome)
		}
		if after := folderEntries(t, f.Dir); !slices.Equal(after, before) {
			t.Fatalf("%s left %v, want %v", source, after, before)
		}
	}
}

// A root folder is an ordinary existing folder to a command that names it.
func TestCommandsAcceptARootFolderByName(t *testing.T) {
	f := newWriteLegProgram(t, "job-root-by-name", nil)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(f.Dir, "main.txt"), []byte("text\n"), 0o644))
	for _, root := range []string{`.`, `"$scratch"`} {
		for _, source := range []string{
			`mkdir -p ` + root,
			`mkdir -p ` + root + ` && cat main.txt > ` + root + `/copy.txt && rm ` + root + `/copy.txt`,
			`ls ` + root,
			`find ` + root + ` -maxdepth 0`,
			`touch ` + root,
			`chmod 755 ` + root,
			`chmod 700 ` + root + ` && stat -c '%a' ` + root,
		} {
			if outcome, _ := f.RunToCompletion(t, source); outcome.Status != 0 || outcome.Refusal != nil || outcome.Stderr != "" {
				t.Errorf("%s: status %d, refusal %+v, stderr %q", source, outcome.Status, outcome.Refusal, outcome.Stderr)
			}
		}
		// Whether or not the platform allows the date, the root stays the folder it was.
		if outcome, _ := f.RunToCompletion(t, `touch -t 200001020304 `+root+`; ls `+root); outcome.Status != 0 || outcome.Refusal != nil {
			t.Errorf("root %s was lost after an early date: %+v", root, outcome)
		}
	}
}
