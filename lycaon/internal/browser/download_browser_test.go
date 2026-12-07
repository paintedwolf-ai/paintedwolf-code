package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/testutil"
)

const downloadFixturePage = `<!doctype html><meta charset="utf-8">
<a id="download" download="attachment.txt" href="payload.txt">Download</a>`

func downloadFixture(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	payload := []byte("Browser attachment payload.\n")
	testutil.FailErr(t, "write page", os.WriteFile(filepath.Join(dir, "index.html"), []byte(downloadFixturePage), 0o600))
	testutil.FailErr(t, "write payload", os.WriteFile(filepath.Join(dir, "payload.txt"), payload, 0o600))
	return dir, payload
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	testutil.FailErr(t, "read dir", err)
	names := make([]string, 0, len(list))
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

func TestCaptureDownloadsPersistOnlyIntoChosenDestination(t *testing.T) {
	if testing.Short() {
		t.Skip("browser capture")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	click := []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#download"}}}

	t.Run("denied without destination", func(t *testing.T) {
		site, _ := downloadFixture(t)
		home, err := os.UserHomeDir()
		testutil.FailErr(t, "home", err)
		stray := filepath.Join(home, "Downloads", "attachment.txt")
		if _, err := os.Lstat(stray); err == nil {
			t.Skipf("%s already exists", stray)
		}
		out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{ProjectDir: site, Path: "index.html", Actions: click, Width: 400, Height: 300})
		testutil.FailErr(t, "capture", err)
		for _, d := range out.Downloads {
			if d.State == DownloadCompleted || d.Path != "" {
				t.Fatalf("download persisted without a destination: %+v", d)
			}
		}
		if got := entries(t, site); len(got) != 2 {
			t.Fatalf("site gained files: %v", got)
		}
		if _, err := os.Lstat(stray); err == nil {
			t.Fatalf("download persisted at %s", stray)
		}
	})

	t.Run("chosen destination keeps exact bytes", func(t *testing.T) {
		site, payload := downloadFixture(t)
		dest := t.TempDir()
		existing := filepath.Join(dest, "attachment.txt")
		testutil.FailErr(t, "seed existing", os.WriteFile(existing, []byte("keep"), 0o600))
		out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{ProjectDir: site, Path: "index.html", Actions: click, Width: 400, Height: 300, DownloadDir: dest})
		testutil.FailErr(t, "capture", err)
		if len(out.Downloads) != 1 || out.Downloads[0].State != DownloadCompleted {
			t.Fatalf("downloads = %+v", out.Downloads)
		}
		d := out.Downloads[0]
		sum := sha256.Sum256(payload)
		if filepath.Dir(d.Path) != dest || d.Bytes != int64(len(payload)) || d.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("download record = %+v", d)
		}
		got, err := os.ReadFile(d.Path)
		testutil.FailErr(t, "read download", err)
		if string(got) != string(payload) {
			t.Fatalf("download bytes = %q", got)
		}
		if kept, _ := os.ReadFile(existing); string(kept) != "keep" {
			t.Fatalf("existing file replaced: %q", kept)
		}
		if names := entries(t, dest); len(names) != 2 {
			t.Fatalf("destination entries = %v", names)
		}
	})
}

func TestSafeDownloadName(t *testing.T) {
	for in, want := range map[string]string{
		"report.pdf": "report.pdf", "../../etc/passwd": "passwd", "": "download",
		".bashrc": "download.bashrc", "a\\b\x01.txt": "b.txt",
	} {
		if got := safeDownloadName(in); got != want {
			t.Errorf("safeDownloadName(%q) = %q, want %q", in, got, want)
		}
	}
}
