package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWholeFileChoicesLandReviewedBytes(t *testing.T) {
	const worker = "worker change\n"
	for reason, project := range map[readyChoice]string{
		readyChoiceLarge:  strings.Repeat("p", promoteConflictMaxFileBytes+1),
		readyChoiceOpaque: "p\x00p",
	} {
		actions := reason.actions()
		if len(actions) != 3 {
			t.Fatalf("%s actions %v", reason, actions)
		}
		for _, action := range actions {
			t.Run(string(reason)+"/"+string(action), func(t *testing.T) {
				r := newSharedFileResult(t, func(t *testing.T, file string) { writeProject(t, file, "base\n") }, workerWrites(worker), func(t *testing.T, file string) { writeProject(t, file, project) })
				_, err := r.service.PreviewForSession(t.Context(), "parent", r.jobID, PromoteDetailHunks, nil)
				testutil.FailErr(t, "preview", err)
				promote := func(res api.WorkerPromoteResolution) error {
					res.Path = sharedFile
					_, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{res}})
					return err
				}
				err = promote(api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "new text\n"})
				var reject *toolrejection.ToolReject
				if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired || reject.Data["whole_file_count"] != 1 {
					t.Fatalf("unexpected refusal %#v", err)
				}
				if choices, _ := reject.Data[string(reason)+"_file_choices"].([]string); len(choices) != 1 {
					t.Fatalf("missing choices for %s: %v", reason, reject.Data)
				}
				testutil.FailErr(t, "land choice", promote(api.WorkerPromoteResolution{Action: action}))
				got, err := os.ReadFile(r.file)
				testutil.FailErr(t, "read landed file", err)
				want := project
				if action == api.WorkerPromoteResolutionActionKeepTheirs {
					want = worker
				}
				if string(got) != want {
					t.Fatalf("landed %d bytes, want %d", len(got), len(want))
				}
			})
		}
	}
}

func TestMixedWholeFileChoicesStayWithTheirPath(t *testing.T) {
	const other = "image.bin"
	const opaque = "p\x00p"
	checkpointPath := layeredfs.QualifiedPath{RootID: sharedPath.RootID, Rel: other}
	r := newSharedFileResult(t, func(t *testing.T, file string) {
		writeProject(t, file, "base\n")
		writeProject(t, filepath.Join(filepath.Dir(file), other), "base\n")
	}, func(t *testing.T, core *layeredfs.Core) {
		workerWrites("worker\n")(t, core)
		_, err := core.WriteFile(checkpointPath, []byte("worker\n"), 0644)
		testutil.FailErr(t, "edit second file", err)
	}, func(t *testing.T, file string) {
		writeProject(t, file, strings.Repeat("x", promoteConflictMaxFileBytes+1))
		writeProject(t, filepath.Join(filepath.Dir(file), other), opaque)
	})
	in := api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{
		{Path: sharedFile, Content: "not reviewed"}, {Path: other, Content: "not reviewed"},
	}}
	_, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, in)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.OverlayPromoteResolutionsRequired || reject.Data["whole_file_count"] != 2 {
		t.Fatalf("expected both conflicts, got %#v", err)
	}
	for key, path := range map[string]string{"large_file_choices": sharedFile, "opaque_file_choices": other} {
		choices, _ := reject.Data[key].([]string)
		if len(choices) != 1 || !strings.Contains(choices[0], path) {
			t.Fatalf("%s = %v, want only %s", key, choices, path)
		}
	}
	in.Resolutions = []api.WorkerPromoteResolution{
		{Path: sharedFile, Action: api.WorkerPromoteResolutionActionKeepTheirs},
		{Path: other, Action: api.WorkerPromoteResolutionActionKeepOurs},
	}
	_, err = r.service.PromoteOverlay(t.Context(), "parent", r.jobID, in)
	testutil.FailErr(t, "land both choices", err)
	for path, want := range map[string]string{sharedFile: "worker\n", other: opaque} {
		got, err := os.ReadFile(filepath.Join(filepath.Dir(r.file), path))
		testutil.FailErr(t, "read landed version", err)
		if string(got) != want {
			t.Fatalf("landed %d bytes for %s, want %d", len(got), path, len(want))
		}
	}
}
