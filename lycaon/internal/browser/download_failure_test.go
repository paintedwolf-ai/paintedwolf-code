package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDownloadFailuresBeforeReview(t *testing.T) {
	for _, tc := range []struct {
		name  string
		dir   string
		admit AdmitDownloads
		cause error
	}{
		{"missing destination", filepath.Join(t.TempDir(), "missing"), admitAny, os.ErrNotExist},
		{"missing reviewer", t.TempDir(), nil, errors.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newTestDownloads(t.TempDir(), tc.dir, tc.admit)
			completeDownload(t, d, "g1", "a.txt", []byte("first"))
			completeDownload(t, d, "g2", "b.txt", []byte("second"))
			taken := d.take()
			defer taken.close()
			got := taken.publish(t.Context(), fseffect.Replace)
			if len(got) != 2 {
				t.Fatalf("downloads = %+v", got)
			}
			for _, file := range got {
				if file.State != DownloadPending || file.Path != "" || !errors.Is(file.Failure, tc.cause) {
					t.Errorf("download = %+v, want incomplete with %v", file, tc.cause)
				}
			}
		})
	}
}

func TestDownloadFailuresLeaveOtherFilesIntact(t *testing.T) {
	dir := t.TempDir()
	d := newTestDownloads(t.TempDir(), dir, admitAny)
	completeDownload(t, d, "g1", "missing", []byte("a"))
	completeDownload(t, d, "g2", "taken", []byte("b"))
	completeDownload(t, d, "g3", "saved", []byte("c"))
	taken := d.take()
	defer taken.close()
	testutil.FailErr(t, "lose held file", os.Remove(taken.files[0]))
	stage(t, dir, "taken", nil)
	for i := 1; i < 100; i++ {
		stage(t, dir, "taken ("+strconv.Itoa(i)+")", nil)
	}
	got := taken.publish(t.Context(), fseffect.Replace)
	if len(got) != 3 || got[2].State != DownloadCompleted || got[2].Path != filepath.Join(dir, "saved") {
		t.Fatalf("downloads = %+v", got)
	}
	for i, cause := range []error{os.ErrNotExist, os.ErrExist} {
		if got[i].State != DownloadPending || got[i].Path != "" || !errors.Is(got[i].Failure, cause) {
			t.Errorf("download %d = %+v, want incomplete with %v", i, got[i], cause)
		}
	}
}
