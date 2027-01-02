package contract

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// durableWorkspaceIDExemptions records physical workspace observations.
var durableWorkspaceIDExemptions = map[string]string{}

func TestDurableTablesDoNotKeyOnPhysicalWorkspace(t *testing.T) {
	t.Parallel()
	store := testdbfixture.Open(t, "store.db")
	rows, err := store.QueryContext(t.Context(), `
		SELECT tl.name
		FROM pragma_table_list AS tl
		JOIN pragma_table_info(tl.name) AS col ON col.name = 'workspace_id'
		WHERE tl.schema = 'main' AND tl.type = 'table'
		ORDER BY tl.name
	`)
	contractcheck.FailErr(t, "list tables with workspace_id", err)
	defer func() { _ = rows.Close() }()
	var offenders []string
	for rows.Next() {
		var name string
		contractcheck.FailErr(t, "scan table", rows.Scan(&name))
		if _, exempt := durableWorkspaceIDExemptions[name]; !exempt {
			offenders = append(offenders, name)
		}
	}
	contractcheck.FailErr(t, "iterate tables", rows.Err())
	if len(offenders) > 0 {
		t.Fatalf("durable tables key on the physical workspace id: %s\n"+
			"That hash changes with the root set. Key durable source rows on project_id "+
			"plus branch_id, or record the reason in durableWorkspaceIDExemptions.",
			strings.Join(offenders, ", "))
	}
}

// sourceIdentityOwners address files by project, branch, root, and path.
var sourceIdentityOwners = []string{
	filepath.Join("lycaon", "internal", "sourceledger"),
	filepath.Join("lycaon", "internal", "editordoc"),
}

const sourceWorkspaceImportPath = "github.com/lycaon/lycaon/internal/sourceworkspace"

func findSourceWorkspaceUses(rel, path string, src any) ([]string, error) {
	file, parseErr := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if parseErr != nil {
		return nil, parseErr
	}
	aliases := map[string]bool{}
	var offenders []string
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != sourceWorkspaceImportPath {
			continue
		}
		if imp.Name == nil {
			aliases["sourceworkspace"] = true
			continue
		}
		switch imp.Name.Name {
		case "_":
			offenders = append(offenders, rel+": imports "+sourceWorkspaceImportPath+" as _")
		case ".":
			offenders = append(offenders, rel+": dot-imports "+sourceWorkspaceImportPath)
		default:
			aliases[imp.Name.Name] = true
		}
	}
	if len(aliases) == 0 {
		return offenders, nil
	}
	foundSelector := false
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || !aliases[pkg.Name] {
			return true
		}
		foundSelector = true
		offenders = append(offenders, rel+": "+pkg.Name+"."+sel.Sel.Name)
		return true
	})
	if !foundSelector {
		offenders = append(offenders, rel+": imports "+sourceWorkspaceImportPath)
	}
	return offenders, nil
}

func TestSourceWorkspaceImportDetectorCatchesAliasAndIgnoresLocalVar(t *testing.T) {
	t.Parallel()
	aliased := `package p
import sw "github.com/lycaon/lycaon/internal/sourceworkspace"
func f() any { return sw.ID("") }
`
	got, err := findSourceWorkspaceUses("aliased.go", "aliased.go", aliased)
	testutil.FailErr(t, "parse aliased import", err)
	if len(got) != 1 || got[0] != "aliased.go: sw.ID" {
		t.Fatalf("aliased import offenders = %v, want [aliased.go: sw.ID]", got)
	}

	localVar := `package p
func f() string {
	sourceworkspace := struct{ ID string }{ID: "ok"}
	return sourceworkspace.ID
}
`
	got, err = findSourceWorkspaceUses("local.go", "local.go", localVar)
	testutil.FailErr(t, "parse local variable", err)
	if len(got) != 0 {
		t.Fatalf("local variable named sourceworkspace triggered false alarm: %v", got)
	}
}

func TestSourceIdentityOwnersDoNotDerivePhysicalWorkspaces(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	var offenders []string
	for _, dir := range sourceIdentityOwners {
		walkErr := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			found, parseErr := findSourceWorkspaceUses(rel, path, nil)
			if parseErr != nil {
				return parseErr
			}
			offenders = append(offenders, found...)
			return nil
		})
		testutil.FailErr(t, "walk "+dir, walkErr)
	}
	sort.Strings(offenders)
	if len(offenders) > 0 {
		t.Fatalf("source identity owners derive a physical workspace:\n  %s\n"+
			"That identity changes with the root set. Take a sourcebranch.ID instead.",
			strings.Join(offenders, "\n  "))
	}
}
