package native

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const fseffectImportPath = "github.com/lycaon/lycaon/internal/fseffect"

// bannedMutations require write-door attribution, keyed by resolved import path.
var bannedMutations = map[string]map[string]bool{
	"os": {
		"Rename": true, "Remove": true, "RemoveAll": true, "WriteFile": true,
		"Create": true, "OpenFile": true, "Truncate": true, "Mkdir": true,
		"MkdirAll": true, "Chmod": true, "Chown": true, "Lchown": true,
		"Chtimes": true, "Symlink": true, "Link": true,
	},
	fseffectImportPath: {
		"Replace": true, "StageReplace": true, "Remove": true,
		"RemoveTreeGuarded": true, "Rename": true, "RenameNoReplace": true,
		"RenameGuarded": true, "RelocateGuarded": true, "ReplaceByRelocateGuarded": true,
		"ExchangeGuarded": true, "MkdirAll": true, "PublishDirectory": true,
		"RestoreDirectoryMode": true, "OpenWrite": true, "CreateExclusive": true,
		"HardLink": true, "LinkIntoStaging": true, "LinkRegularChild": true,
		"Chmod": true, "UpdateMode": true, "ChangeOwnership": true,
		"ChangeTimes": true, "RestoreNativeTrash": true,
	},
}

func resolvedImports(file *ast.File) (byIdent map[string]string, dotImports []string) {
	byIdent = make(map[string]string, len(file.Imports))
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if spec.Name != nil {
			switch spec.Name.Name {
			case "_":
				continue
			case ".":
				dotImports = append(dotImports, importPath)
			default:
				byIdent[spec.Name.Name] = importPath
			}
			continue
		}
		byIdent[path.Base(importPath)] = importPath
	}
	return byIdent, dotImports
}

func findBannedCalls(fset *token.FileSet, name string, file *ast.File, banned map[string]map[string]bool) []string {
	var offences []string
	imports, dotImports := resolvedImports(file)
	for _, imp := range dotImports {
		if _, ok := banned[imp]; ok {
			offences = append(offences, fmt.Sprintf("%s: dot import of %s", name, imp))
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		importPath, ok := imports[pkg.Name]
		if !ok {
			return true
		}
		if banned[importPath][sel.Sel.Name] {
			offences = append(offences, fmt.Sprintf("%s:%d: %s.%s",
				name, fset.Position(call.Pos()).Line, importPath, sel.Sel.Name))
		}
		return true
	})
	return offences
}

func TestWorkspaceContentReadsUseDescriptorRelativeOpen(t *testing.T) {
	bannedReads := map[string]map[string]bool{
		"os": {"Open": true, "ReadFile": true},
	}
	var offences []string
	fset := token.NewFileSet()
	for _, name := range nativeProductionFiles(t) {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		offences = append(offences, findBannedCalls(fset, name, file, bannedReads)...)
	}
	if len(offences) != 0 {
		sort.Strings(offences)
		t.Fatalf("workspace content read outside fseffect.OpenRead:\n  %s", strings.Join(offences, "\n  "))
	}
}

// doorFiles record attributed workspace mutations.
var doorFiles = map[string]bool{
	"source_write.go":   true,
	"source_removal.go": true,
}

func TestWorkspaceMutationsGoThroughTheWriteDoor(t *testing.T) {
	var offences []string
	fset := token.NewFileSet()
	for _, name := range nativeProductionFiles(t) {
		if doorFiles[name] {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		offences = append(offences, findBannedCalls(fset, name, file, bannedMutations)...)
	}
	if len(offences) == 0 {
		return
	}
	sort.Strings(offences)
	t.Fatalf("workspace mutation outside write door:\n  %s",
		strings.Join(offences, "\n  "))
}

func TestWorkspaceMutationAuditResolvesImportsAndMetadataCalls(t *testing.T) {
	src := `package sample
import (
	fs "github.com/lycaon/lycaon/internal/fseffect"
	hostos "os"
)
type fakeFSEffect struct{}
func (fakeFSEffect) UpdateMode() {}
func run() {
	var fseffect fakeFSEffect
	fseffect.UpdateMode()
	_ = fs.UpdateMode
	fs.UpdateMode(fs.ModeUpdateRequest{})
	fs.ChangeTimes(fs.TimesRequest{})
	fs.RemoveTreeGuarded(fs.Location{}, "")
	fs.RelocateGuarded(fs.Location{}, fs.Location{}, "")
	hostos.WriteFile("x", nil, 0o600)
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic source: %v", err)
	}
	got := findBannedCalls(fset, "sample.go", file, bannedMutations)
	want := []string{
		"sample.go:12: " + fseffectImportPath + ".UpdateMode",
		"sample.go:13: " + fseffectImportPath + ".ChangeTimes",
		"sample.go:14: " + fseffectImportPath + ".RemoveTreeGuarded",
		"sample.go:15: " + fseffectImportPath + ".RelocateGuarded",
		"sample.go:16: os.WriteFile",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("offences =\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func nativeProductionFiles(t *testing.T) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, filepath.Clean(path))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk native package tree: %v", err)
	}
	sort.Strings(files)
	return files
}
