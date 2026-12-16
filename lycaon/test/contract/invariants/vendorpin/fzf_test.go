package vendorpin_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Reconstruct the pinned source without network access and reapply the
// published adapter patch. Neither an omitted hunk nor an unpatched edit
// elsewhere in the included upstream sources may silently change the tree.
func TestFzfPinnedPatch(t *testing.T) {
	root := filepath.Join(contractcheck.RepoRoot(t), "third_party", "fzf")
	read := func(name string) []byte {
		t.Helper()
		if !filepath.IsLocal(name) {
			t.Fatalf("nonlocal source name %q", name)
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		testutil.FailErr(t, name, err)
		return data
	}
	var manifest struct {
		Files []struct {
			Path     string
			SHA256   string
			Included bool
		}
	}
	testutil.FailErr(t, "manifest", json.Unmarshal(read("UPSTREAM-MANIFEST.json"), &manifest))
	pins := map[string]string{}
	for _, entry := range manifest.Files {
		if entry.Included {
			pins[entry.Path] = entry.SHA256
		}
	}
	if len(pins) == 0 {
		t.Fatal("missing upstream files")
	}
	verify := func(name string, data []byte) {
		t.Helper()
		if fmt.Sprintf("%x", sha256.Sum256(data)) != pins[name] {
			t.Errorf("%s differs from the pinned upstream bytes", name)
		}
	}
	patch, err := patchapply.Parse(read("fzf.patch"))
	testutil.FailErr(t, "parse vendored changes", err)
	for _, file := range patch.Files {
		old, name, err := file.Names(1)
		testutil.FailErr(t, "patch paths", err)
		current := read(name)
		reverse, err := patchapply.Reverse(file)
		testutil.FailErr(t, "reverse "+name, err)
		original, err := reverse.Apply(current, patchapply.Options{})
		testutil.FailErr(t, "reconstruct "+name, err)
		if original.Failed != 0 {
			t.Fatalf("%s failed to reverse %d hunks", name, original.Failed)
		}
		if old == "" {
			if len(original.Content) != 0 {
				t.Errorf("%s: added file has a nonempty preimage", name)
			}
		} else {
			verify(old, original.Content)
			delete(pins, old)
		}
		replayed, err := file.Apply(original.Content, patchapply.Options{})
		testutil.FailErr(t, "reapply "+name, err)
		if replayed.Failed != 0 || !bytes.Equal(replayed.Content, current) {
			t.Fatalf("%s cannot be reproduced from its pinned source", name)
		}
	}
	for name := range pins {
		verify(name, read(name))
	}
}
