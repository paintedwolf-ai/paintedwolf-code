package promotionstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestPromotionSeparatesHostFilesFromProjectChanges(t *testing.T) {
	for _, path := range []string{tooloutput.PromoteSpillDir + "/job-a.json", tooloutput.ToolOutputSpillDir + "/answer", tooloutput.AttachmentSpillDir + "/photo", "src/main.py", ".env", "src/__pycache__/main.cpython-314.pyc"} {
		if sandbox.OmitWorkerPath(path) {
			t.Errorf("omitted project file %q", path)
		}
	}
	for _, path := range []string{
		".git/config", "nested/.git/config", "nested/" + settingsoverlay.Rel("local"), "a/" + enginepaths.WorkerPlacementDirPrefix + "test/branch/file",
		settingsoverlay.Rel("overlays/job-a/builtins.py"),
	} {
		if !sandbox.OmitWorkerPath(path) {
			t.Errorf("offered host file %q", path)
		}
	}
}
