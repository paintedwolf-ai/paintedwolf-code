package worker

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Content that the caller supplies for a conflict is reviewed before it lands,
// also when the worker's result is a checkpoint. The worker's own version is not.
func TestCheckpointLandingReviewsContentItsCallerSupplies(t *testing.T) {
	refusal := errors.New("refused by review")
	for name, tc := range map[string]struct {
		resolution api.WorkerPromoteResolution
		answer     error
		reviewed   int
		want       string
	}{
		"supplied content":          {api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "merged\n"}, nil, 1, "merged\n"},
		"supplied content, refused": {api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "merged\n"}, refusal, 1, "project\n"},
		"worker's version":          {api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepTheirs}, nil, 0, "worker\n"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSharedFileResult(t, func(t *testing.T, file string) { writeProject(t, file, "base\n") }, workerWrites("worker\n"), func(t *testing.T, file string) { writeProject(t, file, "project\n") })
			_, err := r.service.PreviewForSession(t.Context(), "parent", r.jobID, PromoteDetailHunks, nil)
			testutil.FailErr(t, "preview", err)
			tc.resolution.Path = sharedFile
			reviewed := 0
			_, err = r.service.PromoteReviewedOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{tc.resolution}},
				func(_ context.Context, files []AuthoredResolution) error {
					reviewed += len(files)
					for _, file := range files {
						if string(file.Before.Bytes) != "project\n" || string(file.After) != "merged\n" {
							t.Errorf("reviewed %q over %q", file.After, file.Before.Bytes)
						}
					}
					return tc.answer
				})
			if !errors.Is(err, tc.answer) {
				t.Errorf("landing = %v, want %v", err, tc.answer)
			}
			got, err := os.ReadFile(r.file)
			testutil.FailErr(t, "read the file", err)
			if reviewed != tc.reviewed || string(got) != tc.want {
				t.Errorf("%d files reviewed and %q on disk, want %d and %q", reviewed, got, tc.reviewed, tc.want)
			}
		})
	}
}
