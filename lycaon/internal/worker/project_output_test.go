package worker

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProjectOutputFoldersLand(t *testing.T) {
	for _, folder := range []string{"copy", "mounted", "baseline"} {
		for _, dir := range []string{tooloutput.PromoteSpillDir, tooloutput.ToolOutputSpillDir, tooloutput.AttachmentSpillDir} {
			for _, edit := range []string{"alone", "beside edit"} {
				t.Run(folder+"/"+dir+"/"+edit, func(t *testing.T) {
					f, task, w := claimReportFolder(t, folder)
					w.writeChild(dir)
					if edit == "beside edit" {
						w.write("main.go")
					}
					won, err := f.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
					if err != nil || !won {
						t.Fatalf("complete worker: won=%v err=%v", won, err)
					}
					svc := newMergeServiceForFixture(t, f)
					landed, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "land project output", err)
					if landed.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("landing: %+v", landed)
					}
					assertFileHolds(t, filepath.Join(f.source, dir, "x"), "package changed\n")
					want := "package main\n"
					if edit == "beside edit" {
						want = "package changed\n"
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), want)
				})
			}
		}
	}
}
