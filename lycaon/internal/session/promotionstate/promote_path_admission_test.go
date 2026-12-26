package promotionstate

import (
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

func TestPromotionSeparatesHostFilesFromProjectChanges(t *testing.T) {
	for _, path := range []string{"src/main.py", ".env", "src/__pycache__/main.cpython-314.pyc"} {
		if OmitOverlayPromotePath(path) {
			t.Errorf("omitted project file %q", path)
		}
	}
	for _, path := range []string{
		tooloutput.PromoteSpillDir + "/job-a.json",
		settingsoverlay.Rel("overlays/job-a/builtins.py"),
	} {
		if !OmitOverlayPromotePath(path) {
			t.Errorf("offered host file %q", path)
		}
	}
}
