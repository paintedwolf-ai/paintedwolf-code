package tsparse

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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
	digest := sha256.New()
	files := os.DirFS(filepath.Join(root, "..", "third_party", "gotreesitter"))
	err = fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && slices.Contains([]string{".github", "cmd", "docs", "testdata"}, entry.Name()):
			return fs.SkipDir
		case entry.IsDir() || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".md"):
			return nil
		}
		content, err := fs.ReadFile(files, path)
		fmt.Fprintf(digest, "%s\x00%d\x00", path, len(content))
		digest.Write(content)
		return err
	})
	testutil.FailErr(t, "read the parser", err)
	if want := string(version[1]) + "+" + hex.EncodeToString(digest.Sum(nil)[:8]); ParserRevision != want {
		t.Fatalf("ParserRevision = %q, want %q", ParserRevision, want)
	}
}
