package findings

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
)

// Every declared lockfile is recognised at any depth and in any case: a
// basename exactly, a suffix on any name that ends with it.
func TestLockfilesFollowTheDeclaredEntries(t *testing.T) {
	for _, entry := range dependencyLockfiles() {
		name := entry.Basename
		if entry.Suffix != "" {
			name = "deps" + entry.Suffix
		}
		for _, uri := range []string{name, "nested/dir/" + strings.ToUpper(name), "file:///repo/" + name} {
			if !isLockfileURI(uri) {
				t.Fatalf("%s is not a lockfile under %+v", uri, entry)
			}
		}
	}
	if isLockfileURI("") {
		t.Fatal("an empty location is a lockfile")
	}
	for name, raw := range map[string]string{
		"repeated": "lockfiles: [{basename: go.sum}, {basename: GO.SUM}]\n",
		"both":     "lockfiles: [{basename: go.sum, suffix: .sum}]\n",
		"neither":  "lockfiles: [{}]\n",
		"path":     "lockfiles: [{basename: sub/go.sum}]\n",
		"empty":    "lockfiles: []\n",
		"field":    "lockfiles: [{basename: go.sum, other: x}]\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadDependencyLockfiles(read); err == nil {
			t.Fatalf("%s catalog accepted", name)
		}
	}
}
