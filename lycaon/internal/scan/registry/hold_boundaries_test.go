package registry

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStampFileBoundary(t *testing.T) {
	dir := t.TempDir()

	// Negative: missing path produces zero stamp with exists=false.
	if st := stampFile(filepath.Join(dir, "missing.yaml")); st.exists || st.size != 0 || st.modifiedNS != 0 {
		t.Fatalf("stampFile(missing) = %+v, want zero stamp", st)
	}

	// Positive: existing regular file produces exists=true with exact size and non-zero mtime.
	p := filepath.Join(dir, "scanners.yaml")
	testutil.FailErr(t, "write scanners.yaml", os.WriteFile(p, []byte("scanners: []\n"), 0o644))
	st := stampFile(p)
	if !st.exists || st.size != int64(len("scanners: []\n")) || st.modifiedNS == 0 {
		t.Fatalf("stampFile(existing) = %+v", st)
	}
}
