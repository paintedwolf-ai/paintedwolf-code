package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// exFAT has neither exclusive renames nor hard links on macOS, as on a memory
// card or a USB stick.
func TestCreateOnlyOnAVolumeWithoutExclusiveRenames(t *testing.T) {
	volume := filepath.Join(t.TempDir(), "volume")
	testutil.FailErr(t, "create mount point", os.Mkdir(volume, 0o700))
	testutil.MountDiskImage(t, volume, "ExFAT")
	target := filepath.Join(volume, "document.txt")
	for _, content := range []string{"first", "second"} {
		result, err := Replace(ReplaceRequest{
			Location: PathLocation(target), Source: strings.NewReader(content), Mode: 0o644, CreateOnly: true,
		})
		if free := content == "first"; result.Publication.Committed() != free || errors.Is(err, os.ErrExist) == free || (free && err != nil) {
			t.Fatalf("%s publication = %v, %v", content, result.Publication, err)
		}
	}
	if saved, err := os.ReadFile(target); err != nil || string(saved) != "first" {
		t.Fatalf("document = %q, %v", saved, err)
	}
	assertNoStagedSiblings(t, volume)
}
