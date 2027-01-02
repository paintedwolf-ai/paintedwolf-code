package graph

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Check every production import, including files hidden by build tags.
// The allowlist closes at relation. Any new package reached from analysis
// needs an explicit review for ambient I/O and host dependencies.
func TestAnalysisHasNoAmbientSourceAccess(t *testing.T) {
	root := os.DirFS("..")
	for _, dir := range []string{"graph", "relation"} {
		checked := 0
		err := fs.WalkDir(root, dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := fs.ReadFile(root, path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
			if err != nil {
				return err
			}
			checked++
			for _, imp := range file.Imports {
				name, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return err
				}
				switch name {
				case "bytes", "cmp", "container/list", "context", "crypto/sha256", "embed", "encoding/hex", "encoding/json", "errors", "fmt", "go/build/constraint", "go/token", "io", "io/fs", "iter", "maps", "path", "slices", "strconv", "strings", "sync", "sync/atomic", "unicode", "unicode/utf8", "github.com/BurntSushi/toml", "github.com/lycaon/lycaon/internal/callform", "github.com/lycaon/lycaon/internal/ecosystem", "github.com/lycaon/lycaon/internal/filekind", "github.com/lycaon/lycaon/internal/sourcegraph/filefacts", "github.com/lycaon/lycaon/internal/sourcegraph/relation", "github.com/lycaon/lycaon/internal/tsparse", "github.com/tidwall/jsonc", "golang.org/x/mod/modfile", "golang.org/x/mod/module", "gopkg.in/yaml.v3":
				default:
					t.Errorf("%s imports unaudited dependency %q", path, name)
				}
			}
			return nil
		})
		if err != nil || checked == 0 {
			t.Fatalf("failed to inspect %s (%d files): %v", dir, checked, err)
		}
	}
}
