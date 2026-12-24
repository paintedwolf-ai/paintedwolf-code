package projectpaths_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const hidden = "hidden"

func waysToHidden(t *testing.T, tc tools.ToolContext, root string) []string {
	t.Helper()
	var ways []string
	for way, resolve := range map[string]func() error{
		"read":  func() error { _, err := projectpaths.ResolveRead(t.Context(), nil, tc, hidden); return err },
		"write": func() error { _, err := projectpaths.ResolveWrite(t.Context(), nil, tc, hidden); return err },
	} {
		if err := resolve(); err == nil {
			ways = append(ways, way)
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: %v", way, err)
		}
	}
	paths, err := projectpaths.NewProgramPaths(t.Context(), nil, tc, "")
	testutil.FailErr(t, "bind invocation", err)
	bound, err := paths.Bind(t.Context(), ".", false)
	testutil.FailErr(t, "bind folder", err)
	names, err := bound.ReadDir()
	testutil.FailErr(t, "list folder", err)
	if slices.Contains(names, hidden) {
		ways = append(ways, "list")
	}
	testutil.FailErr(t, "survey", sandbox.SurveyWalk(t.Context(), root, sandbox.HumanFilesSurveyOptions(), func(entry sandbox.SurveyEntry) (sandbox.SurveyAction, error) {
		if entry.Rel == hidden {
			ways = append(ways, "survey")
		}
		return sandbox.SurveyContinue, nil
	}))
	slices.Sort(ways)
	return ways
}

func TestToolsDoNotReachStagedFiles(t *testing.T) {
	tc, root := readSessionContext(t)
	path := filepath.Join(root, hidden)
	staged, err := fseffect.HoldStaged(root, hidden, "ordinary.txt")
	testutil.FailErr(t, "stage", err)
	testutil.FailErr(t, "write staged file", os.WriteFile(path, []byte("half"), 0o600))
	if ways := waysToHidden(t, tc, root); len(ways) != 0 {
		t.Errorf("a staged file is reached by %v", ways)
	}
	testutil.FailErr(t, "remove staged file", os.Remove(path))
	staged.Retire()
}
