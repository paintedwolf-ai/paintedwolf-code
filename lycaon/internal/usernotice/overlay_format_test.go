package usernotice

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Only the person can repair a format file, so every fault names the file and
// the formats it may declare, and opens the file once its place is known.
func TestFormatFaultsTellThePersonWhatToRepair(t *testing.T) {
	cfg, err := LoadNoticeDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load notices", err)
	catalog := NewCatalog(cfg)
	const path = "/work/shop/.paintedwolf/overlay.yaml"
	shown := map[string]settingsoverlay.FormatFault{}
	for _, fault := range settingsoverlay.FormatFaults() {
		file := &wire.NavigationTarget{RootID: "r1", Path: ".paintedwolf/overlay.yaml", EntryKind: wire.NavigationEntryKindFile}
		format := &settingsoverlay.FormatError{Path: path, Fault: fault, Minimum: 1}
		for _, target := range []*wire.NavigationTarget{nil, file} {
			format.File = target
			if fault == settingsoverlay.FormatFaultFileMissing {
				format.Minimum = settingsoverlay.MaxFormat
				format.Artifact = ".paintedwolf/ignores.yaml"
			}
			host := catalog.HostError(format.NoticeCode(), ContextFromPromptError(format))
			text := host.Message + host.SuggestedAction
			if !strings.Contains(host.Message, path) || !strings.Contains(host.SuggestedAction, path) || !strings.Contains(text, strconv.Itoa(settingsoverlay.MaxFormat)) {
				t.Errorf("%s does not name the file and what it may declare: %+v", fault, host)
			}
			wantAction := wire.NoticeActionOpenFile
			if fault == settingsoverlay.FormatFaultFileMissing {
				wantAction = wire.NoticeActionCreateOverlayFormat
			}
			if host.OpenTarget != target || (len(host.Actions) == 1 && host.Actions[0] == wantAction) != (target != nil) {
				t.Errorf("%s with file %+v: actions %v (want %s) open %+v", fault, target, host.Actions, wantAction, host.OpenTarget)
			}
			if other, taken := shown[host.Message]; taken && other != fault {
				t.Errorf("%s and %s read the same: %s", fault, other, host.Message)
			}
			shown[host.Message] = fault
		}
	}
}
