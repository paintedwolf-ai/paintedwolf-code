package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/processfixture"
)

// These volumes cannot exchange two names, so the last look comes before the
// rename.
func TestComparedReplacementOnVolumesWithoutAnExchange(t *testing.T) {
	for _, filesystem := range []string{"HFS+", "ExFAT", "MS-DOS"} {
		t.Run(filesystem, func(t *testing.T) {
			volume := filepath.Join(t.TempDir(), "volume")
			testutil.FailErr(t, "create mount point", os.Mkdir(volume, 0o700))
			processfixture.MountDiskImage(t, volume, filesystem)
			target := filepath.Join(volume, "document.txt")
			saveInPlace(t, target, "before")
			write := func(content string, compare func(Target, Result) error) error {
				_, err := Replace(ReplaceRequest{
					Location: PathLocation(target), Source: strings.NewReader(content), Mode: 0o600,
					Exchange: content, BeforeCommit: compare,
				})
				return err
			}
			testutil.FailErr(t, "replace file", write("ours", func(Target, Result) error { return nil }))
			err := write("ours again", func(Target, Result) error {
				saveByRename(t, target, "theirs")
				return nil
			})
			if !errors.Is(err, ErrPredicateChanged) {
				t.Fatalf("replace after a save = %v", err)
			}
			if body, err := os.ReadFile(target); err != nil || string(body) != "theirs" {
				t.Fatalf("file = %q, %v", body, err)
			}
			assertNoStagedSiblings(t, volume)
		})
	}
}
