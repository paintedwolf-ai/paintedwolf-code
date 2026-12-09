package findings

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
)

// Every declared lockfile is recognised at any depth and in any case; a name
// that only extends one is not.
func TestLockfilesAreExactlyTheDeclaredBasenames(t *testing.T) {
	for _, name := range dependencyLockfiles() {
		for _, uri := range []string{name, "nested/dir/" + strings.ToUpper(name), "file:///repo/" + name} {
			if !isLockfileURI(uri) {
				t.Fatalf("%s is not a lockfile", uri)
			}
		}
		if isLockfileURI(name+".bak") || isLockfileURI("x"+name) {
			t.Fatalf("a name extending %s is a lockfile", name)
		}
	}
	if isLockfileURI("") {
		t.Fatal("an empty location is a lockfile")
	}
	for name, raw := range map[string]string{
		"repeated": "lockfiles: [go.sum, GO.SUM]\n",
		"path":     "lockfiles: [sub/go.sum]\n",
		"empty":    "lockfiles: []\n",
		"field":    "lockfiles: [go.sum]\nextra: 1\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadDependencyLockfiles(read); err == nil {
			t.Fatalf("%s catalog accepted", name)
		}
	}
}
