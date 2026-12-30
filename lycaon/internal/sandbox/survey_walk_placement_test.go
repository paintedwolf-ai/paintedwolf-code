package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWalkersNeverEnterAPlacementFolder(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, enginepaths.WorkerPlacementDirName(501, "/state"))
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(folder, "worker-branches"), 0o700))
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "kept.txt"), nil, 0o600))
	var seen []string
	err := SurveyWalk(context.Background(), root, SurveyOptions{IncludeHidden: true, IncludeEngineOverlay: true, IncludeVCSMetadata: true},
		func(entry SurveyEntry) (SurveyAction, error) {
			seen = append(seen, entry.Rel)
			return SurveyContinue, nil
		})
	testutil.FailErr(t, "walk", err)
	if len(seen) != 1 || seen[0] != "kept.txt" {
		t.Fatalf("seen = %v", seen)
	}
	if !ShouldSkipDirBaseName(filepath.Base(folder)) || !ShouldSkipDir(filepath.Base(folder), filepath.Base(folder)) {
		t.Fatal("index walkers would enter the folder")
	}
}

// What a survey leaves out is still there, so the walk over the whole tree must show every entry.
func TestWalkingTheEntireTreeLeavesNothingOut(t *testing.T) {
	root := t.TempDir()
	var want []string
	for _, dir := range []string{
		enginepaths.WorkerPlacementDirName(501, "/state"), settingsoverlay.RecoveryRelPath, "nested/" + settingsoverlay.RecoveryRelPath,
		".git", "repo/.git", ".hidden", "node_modules",
	} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o700))
		file := dir + "/file"
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, filepath.FromSlash(file)), nil, 0o600))
		want = append(want, file)
	}
	testutil.FailErr(t, "link a directory", os.Symlink("repo", filepath.Join(root, "alias")))
	want = append(want, "alias")
	var seen []string
	testutil.FailErr(t, "walk", WalkEntireTree(t.Context(), root, func(entry SurveyEntry) (SurveyAction, error) {
		if !entry.IsDir {
			seen = append(seen, entry.Rel)
		}
		return SurveyContinue, nil
	}))
	slices.Sort(seen)
	slices.Sort(want)
	if !slices.Equal(seen, want) {
		t.Fatalf("seen = %v, want %v", seen, want)
	}
}
