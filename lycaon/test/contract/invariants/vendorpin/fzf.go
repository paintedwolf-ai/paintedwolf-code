package vendorpin

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Reconstruct the pinned source without network access and reapply the
// published adapter patch. Neither an omitted hunk nor an unpatched edit
// elsewhere in the included upstream sources may silently change the tree.
func fzfPinnedPatch(r *invariants.Run) {
	read := func(name string) []byte {
		if !filepath.IsLocal(name) {
			r.Must(fmt.Errorf("nonlocal source name %q", name))
		}
		return r.Bytes("third_party/fzf/" + name)
	}
	var manifest struct {
		Files []struct {
			Path     string
			SHA256   string
			Included bool
		}
	}
	r.Must(json.Unmarshal(read("UPSTREAM-MANIFEST.json"), &manifest))
	pins := map[string]string{}
	for _, entry := range manifest.Files {
		if entry.Included {
			pins[entry.Path] = entry.SHA256
		}
	}
	r.Expect(len(pins), "upstream files")
	verify := func(name string, data []byte) {
		if fmt.Sprintf("%x", sha256.Sum256(data)) != pins[name] {
			r.Report("%s differs from the pinned upstream bytes", name)
		}
	}
	patch, err := patchapply.Parse(read("fzf.patch"))
	r.Must(err)
	for _, file := range patch.Files {
		old, name, err := file.Names(1)
		r.Must(err)
		current := read(name)
		reverse, err := patchapply.Reverse(file)
		r.Must(err)
		original, err := reverse.Apply(current, patchapply.Options{})
		r.Must(err)
		if original.Failed != 0 {
			r.Report("%s failed to reverse %d hunks", name, original.Failed)
		}
		if old == "" {
			if len(original.Content) != 0 {
				r.Report("%s: added file has a nonempty preimage", name)
			}
		} else {
			verify(old, original.Content)
			delete(pins, old)
		}
		replayed, err := file.Apply(original.Content, patchapply.Options{})
		r.Must(err)
		if replayed.Failed != 0 || !bytes.Equal(replayed.Content, current) {
			r.Report("%s cannot be reproduced from its pinned source", name)
		}
	}
	for name := range pins {
		verify(name, read(name))
	}
}
