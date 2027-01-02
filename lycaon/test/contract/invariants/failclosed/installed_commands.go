package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const (
	approvalRuleDir   = "internal/settings"
	commandProgramDir = "internal/commandprogram"
	programTextDir    = "internal/commandprogram/programtext"
)

// installedCommandsHaveOneReading requires the package that matches approval
// rules to take a stage's words only through InstalledCommands, and every
// function that reads a stage's words to leave ResolveCommand alone: that reads
// the host's own command language, which knows neither the installed program's
// options nor its aliases. It does not follow words handed to another function
// or a stage handed on whole.
func installedCommandsHaveOneReading(r *invariants.Run) {
	stage, ok := r.TypedPackage("internal/toolcontract").Types.Scope().Lookup("ExecutionStage").(*types.TypeName)
	if !ok {
		r.Fatalf("internal/toolcontract.ExecutionStage is not a type")
	}
	argv, _, _ := types.LookupFieldOrMethod(stage.Type(), false, stage.Pkg(), "Argv")
	if _, ok := argv.(*types.Var); !ok {
		r.Fatalf("internal/toolcontract.ExecutionStage has no field Argv")
	}
	installed := r.TypedPackage(programTextDir).Types.Scope().Lookup("InstalledCommands")
	statement := r.TypedPackage(commandProgramDir).Types.Scope().Lookup("ResolveCommand")

	readings := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		rules := pkg.Types == r.TypedPackage(approvalRuleDir).Types
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				id := invariants.ID{Call: "check", Finding: "violation", Key: pkg.Files[i].Rel + ":" + fn.Name.Name}
				read := map[ast.Expr]bool{}
				var words []*ast.SelectorExpr
				var statements []*ast.CallExpr
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						switch callee := typeutil.Callee(pkg.Info, n); {
						case callee == nil:
						case callee == installed && len(n.Args) == 1:
							read[ast.Unparen(n.Args[0])] = true
						case callee == statement:
							statements = append(statements, n)
						}
					case *ast.SelectorExpr:
						if pkg.Info.Uses[n.Sel] == argv {
							words = append(words, n)
						}
					}
					return true
				})
				for _, word := range words {
					if read[word] {
						readings++
					} else if rules {
						r.ReportAt(word.Pos(), id, "%s reads a stage's words itself; take the commands a rule covers from programtext.InstalledCommands", fn.Name.Name)
					}
				}
				if len(words) > 0 {
					for _, call := range statements {
						r.ReportAt(call.Pos(), id, "%s reads a stage's words as the host's own command; use programtext.InstalledCommands", fn.Name.Name)
					}
				}
			}
		}
	}
	r.Expect(readings, "stages whose commands InstalledCommands names")
}
