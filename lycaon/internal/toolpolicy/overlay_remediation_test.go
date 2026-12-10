package toolpolicy

import (
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A content write to any format-gated overlay file, at any overlay root, is a
// repair; other overlay files are not.
func TestOverlayRepairWritesAreTheFormatGatedFiles(t *testing.T) {
	const writer = "edit"
	if !toolcontract.MutatesContent(writer) {
		t.Fatalf("%s does not mutate content", writer)
	}
	for _, name := range settingsoverlay.FormatGatedFiles() {
		rel := settingsoverlay.Rel(name)
		for _, path := range []string{rel, "nested/" + rel} {
			if !isOverlayRemediationWrite(writer, map[string]any{"path": path}) {
				t.Fatalf("write to %s is not a repair", path)
			}
		}
	}
	if isOverlayRemediationWrite(writer, map[string]any{"path": settingsoverlay.Rel(settingsoverlay.BasenameLimits)}) {
		t.Fatal("a write to an ungated overlay file is a repair")
	}
}
