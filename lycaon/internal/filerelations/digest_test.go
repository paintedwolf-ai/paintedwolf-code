package filerelations

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDigestChargesActualReadsAndRejectsChangedFiles(t *testing.T) {
	for _, name := range []string{"grow", "shrink", "replace", "grow past budget"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "data")
			testutil.FailErr(t, "seed", os.WriteFile(path, []byte("abcd"), 0o600))
			root, err := fseffect.OpenReadRoot(dir)
			testutil.FailErr(t, "root", err)
			defer func() { _ = root.Close() }()
			file, _, err := root.OpenCanonicalFile("data")
			testutil.FailErr(t, "open", err)
			defer func() { _ = file.Close() }()
			before, err := file.Stat()
			testutil.FailErr(t, "metadata", err)
			prefix := make([]byte, 1)
			_, err = io.ReadFull(file, prefix)
			testutil.FailErr(t, "first byte", err)

			w := &walk{ctx: t.Context(), root: root}
			wantErr, charged := fseffect.ErrPredicateChanged, int64(4)
			switch name {
			case "replace":
				testutil.FailErr(t, "replacement", os.WriteFile(path+".new", []byte("efgh"), 0o600))
				testutil.FailErr(t, "rename", os.Rename(path+".new", path))
			case "shrink":
				testutil.FailErr(t, "truncate", os.Truncate(path, 2))
				charged = 2
			case "grow", "grow past budget":
				testutil.FailErr(t, "grow", os.Truncate(path, 8))
				charged = 8
				if name == "grow past budget" {
					w.hashed = maxHashedBytes - before.Size()
					wantErr, charged = ErrWorkBudget, maxHashedBytes+1
				}
			}
			var row recordrelations.ObservedFilesRow
			err = w.hashOpened("data", before, io.MultiReader(bytes.NewReader(prefix), file), &row)
			if !errors.Is(err, wantErr) || w.hashed != charged || row.ContentSha256 != nil || row.Size != nil {
				t.Fatalf("read %d, err %v, row %+v", w.hashed, err, row)
			}
		})
	}
}
