//go:build darwin || linux

package fseffect

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sync/errgroup"

	"github.com/lycaon/lycaon/internal/testutil"
)

// One iteration saves every file once.
func BenchmarkNotedSaves(b *testing.B) {
	for _, noted := range []bool{false, true} {
		for _, shape := range []struct{ files, together int }{{1, 1}, {1000, 1}, {1000, 16}} {
			b.Run(fmt.Sprintf("noted=%v/files=%d/together=%d", noted, shape.files, shape.together), func(b *testing.B) {
				if noted {
					end, err := KeepStagedNotes(b.TempDir(), b.TempDir())
					testutil.FailErr(b, "keep notes", err)
					b.Cleanup(func() { testutil.FailErr(b, "end notes", end()) })
				}
				folder := b.TempDir()
				for b.Loop() {
					var group errgroup.Group
					group.SetLimit(shape.together)
					for i := range shape.files {
						group.Go(func() error {
							_, err := Replace(ReplaceRequest{
								Location: PathLocation(filepath.Join(folder, fmt.Sprintf("%d.txt", i))),
								Source:   strings.NewReader("content"), Mode: 0o600,
								BeforeCommit: func(Target, Result) error { return nil },
							})
							return err
						})
					}
					testutil.FailErr(b, "save", group.Wait())
				}
			})
		}
	}
}
