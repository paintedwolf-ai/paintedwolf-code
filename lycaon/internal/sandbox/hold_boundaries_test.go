package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurveyReadDirAndWalkStreamingDirBoundaries(t *testing.T) {
	outside := t.TempDir()
	testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600))

	root := t.TempDir()
	testutil.FailErr(t, "write visible", os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644))
	testutil.FailErr(t, "write hidden", os.WriteFile(filepath.Join(root, ".hidden"), []byte("h"), 0o644))
	testutil.FailErr(t, "symlink dir", os.Symlink(outside, filepath.Join(root, "escape-dir")))

	// SurveyReadDir: lists visible file + classifies symlink without descending, skips hidden when IncludeHidden=false.
	entries, err := SurveyReadDir(root, ".", SurveyOptions{IncludeHidden: false})
	testutil.FailErr(t, "SurveyReadDir", err)
	var sawFile, sawSymlink, sawHidden, sawOutside bool
	for _, e := range entries {
		switch filepath.Base(e.Rel) {
		case "a.txt":
			sawFile = true
		case "escape-dir":
			sawSymlink = e.IsSymlink && !e.IsDir
		case ".hidden":
			sawHidden = true
		case "secret.txt":
			sawOutside = true
		}
	}
	if !sawFile || !sawSymlink || sawHidden || sawOutside {
		t.Fatalf("SurveyReadDir unexpected entries: %+v", entries)
	}

	// Negative: SurveyReadDir on missing dir returns error.
	if _, err := SurveyReadDir(filepath.Join(root, "missing"), ".", SurveyOptions{}); err == nil {
		t.Fatal("SurveyReadDir accepted missing directory")
	}

	// walkStreamingDir via SurveyWalk(Stream: true): visits inside file, never descends symlink, respects cancellation.
	var visited []string
	err = SurveyWalk(context.Background(), root, SurveyOptions{Stream: true}, func(e SurveyEntry) (SurveyAction, error) {
		visited = append(visited, e.Rel)
		return SurveyContinue, nil
	})
	testutil.FailErr(t, "SurveyWalk streaming", err)
	for _, p := range visited {
		if p == "escape-dir/secret.txt" {
			t.Fatalf("streaming SurveyWalk descended into symlinked directory: %v", visited)
		}
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SurveyWalk(cancelled, root, SurveyOptions{Stream: true}, func(SurveyEntry) (SurveyAction, error) { return SurveyContinue, nil }); err == nil {
		t.Fatal("streaming SurveyWalk ignored cancelled context")
	}
}
