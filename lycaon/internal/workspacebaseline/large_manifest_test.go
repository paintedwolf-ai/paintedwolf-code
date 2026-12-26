package workspacebaseline_test

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestCaptureLargeWorkerManifest(t *testing.T) {
	root, branch := t.TempDir(), t.TempDir()
	store := workspacebaseline.New(nil, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "manifests"))
	testutil.FailErr(t, "write photo", os.WriteFile(filepath.Join(branch, "photo"), bytes.Repeat([]byte("a"), 3<<20), 0o600))
	ref, err := store.Capture(t.Context(), "prior", workspacebaseline.Branch(nil, branch))
	testutil.FailErr(t, "capture photo", err)
	r, err := workspacebaseline.Open(t.Context(), ref, workspacebaseline.ContentStore(ref))
	testutil.FailErr(t, "open manifest", err)
	entry, ok, err := r.Lookup(t.Context(), "photo")
	if err != nil || !ok || !entry.Opaque || entry.SHA256 != "" || entry.Size != 3<<20 {
		t.Fatalf("entry=%+v found=%v err=%v", entry, ok, err)
	}
	testutil.FailErr(t, "close manifest", r.Close())
	raw, err := os.ReadFile(ref)
	testutil.FailErr(t, "read manifest", err)
	var buf bytes.Buffer
	out := gzip.NewWriter(&buf)
	_, err = out.Write(raw)
	testutil.FailErr(t, "compress", err)
	testutil.FailErr(t, "finish compression", out.Close())
	t.Logf("manifest=%s", base64.StdEncoding.EncodeToString(buf.Bytes()))
}
