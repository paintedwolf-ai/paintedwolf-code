package command_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestABackgroundJobBelongsToTheFolderItStartsIn(t *testing.T) {
	docs := t.TempDir()
	for source, want := range map[string]string{"sleep 60 &": "r1", "cd " + docs + "; sleep 60 &": "docs"} {
		t.Run(want, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.Roots = append(tc.Source.Roots, projectroot.RootRef{ID: "docs", Label: "docs", Path: docs})
			}
			raw, err := f.Call(t, t.Context(), source)
			testutil.FailErr(t, "start job", err)
			within := func(folder bgprocess.Folder) int {
				return len(f.Background.ProjectProcessesUnderRoot(t.Context(), "", map[string]struct{}{f.Session: {}}, folder))
			}
			if got := within(bgprocess.Folder{}); got != 1 {
				t.Fatalf("%d running commands after %s", got, raw)
			}
			for _, rootID := range []string{"r1", "docs"} {
				// The folder has moved, so only its ID can find the job.
				if got := within(bgprocess.Folder{RootID: rootID, Dir: t.TempDir()}) == 1; got != (rootID == want) {
					t.Errorf("job in folder %s: %v", rootID, got)
				}
			}
		})
	}
}
