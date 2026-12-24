package tsparse

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

// Stored results are kept by this revision, so it must follow the parser.
func TestParserRevisionNamesTheParserInUse(t *testing.T) {
	root := testpath.ModuleRoot()
	module, err := os.ReadFile(filepath.Join(root, "go.mod"))
	testutil.FailErr(t, "read go.mod", err)
	version := regexp.MustCompile(`(?m)^\s*github\.com/odvcencio/gotreesitter (\S+)$`).FindSubmatch(module)
	if version == nil {
		t.Fatal("go.mod does not name the parser")
	}
	patch, err := os.ReadFile(filepath.Join(root, "..", "third_party", "gotreesitter.patch"))
	testutil.FailErr(t, "read the parser changes", err)
	digest := sha256.Sum256(patch)
	if want := string(version[1]) + "+" + hex.EncodeToString(digest[:8]); ParserRevision != want {
		t.Fatalf("ParserRevision = %q, want %q", ParserRevision, want)
	}
}
