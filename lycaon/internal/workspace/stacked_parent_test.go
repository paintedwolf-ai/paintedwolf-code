package workspace

import (
	"io/fs"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestSealedParentAndReviewAgreeOnEntryKinds(t *testing.T) {
	store, err := checkpoint.NewStore(t.TempDir())
	testutil.FailErr(t, "open checkpoint store", err)
	for _, tc := range []struct {
		mode fs.FileMode
		want layeredfs.EntryKind
	}{
		{0, layeredfs.EntryRegular}, {fs.ModeDir, layeredfs.EntryDirectory}, {fs.ModeSymlink, layeredfs.EntrySymlink},
		{fs.ModeNamedPipe, ""}, {fs.ModeSocket, ""}, {fs.ModeDevice, ""},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			file := workspacebaseline.File{Mode: uint32(tc.mode | 0600)}
			if tc.mode == fs.ModeSymlink {
				file.LinkTarget = "target"
			}
			for _, deleted := range []bool{false, true} {
				change := workspacebaseline.OverlayChange{RootID: "root", Rel: "item", Final: file, Body: func(string) ([]byte, error) {
					if tc.mode != 0 {
						t.Fatal("read content from a non-file")
					}
					return []byte("data"), nil
				}}
				kind := workspacebaseline.ChangeCreated
				if deleted {
					change.BaseExists, change.Base, change.Final = true, file, workspacebaseline.File{Deleted: true}
					kind = workspacebaseline.ChangeDeleted
				}
				entry, err := sealedManifestEntry(store, change)
				review, reviewErr := BaselineChanges(nil, []workspacebaseline.Change{{Kind: kind, FileType: tc.mode, Path: change.Rel}})
				if tc.want == "" {
					if err == nil || reviewErr == nil {
						t.Fatalf("unsupported mode accepted, deleted=%v: seal=%v review=%v", deleted, err, reviewErr)
					}
					continue
				}
				testutil.FailErr(t, "seal parent entry", err)
				testutil.FailErr(t, "review entry", reviewErr)
				if entry.Deleted != deleted || layeredfs.ObservedKind(entry.Kind, entry.Base.Kind, entry.Deleted) != tc.want || len(review.Entries) != 1 || review.Entries[0].Kind != tc.want || review.Entries[0].Deleted != deleted {
					t.Fatalf("deleted=%v: sealed=%+v review=%+v", deleted, entry, review)
				}
			}
		})
	}
}
