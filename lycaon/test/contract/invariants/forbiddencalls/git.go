package forbiddencalls

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var gitDoor = []invariants.Invariant{{
	Name:    "git-one-door",
	Claim:   "Every git subprocess goes through gitexec: no PATH lookup, no fixed binary path, no direct exec, and no scoped config writes.",
	Anchors: []invariants.Anchor{invariants.Package("internal/gitexec")},
	Exempt: []invariants.Exemption{
		{Key: "test/contract/invariants/forbiddencalls/git.go:<package>", Reason: "the check names the forbidden path to detect and report it"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.Contains(value, "/usr/bin/git") {
					r.ReportAt(lit.Pos(), f.Site(lit.Pos()), "literal /usr/bin/git")
				}
			})
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			for _, finding := range scanGitOneDoor(f) {
				r.ReportAt(finding.pos, f.Site(finding.pos), "%s", finding.what)
			}
		}
	},
}, {
	Name: "private-git-uses-the-recorded-branch",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools", "PrepareGitView"),
		invariants.Func("internal/layeredfs/privategit", "PrepareManagerViewOperation"),
		invariants.Func("internal/layeredfs/privategit", "PrepareViewGitOperation"),
	},
	Check: checkPrivateGitBinding,
}}

type gitFinding struct {
	pos  token.Pos
	what string
}

func scanGitOneDoor(f *invariants.GoFile) []gitFinding {
	var out []gitFinding
	invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
		if isLookPathGit(call) {
			out = append(out, gitFinding{call.Pos(), `LookPath("git")`})
		} else if bin, ok := gitExecBinaryLiteral(call); ok {
			out = append(out, gitFinding{call.Pos(), "direct exec of " + bin})
		}
	})
	completeReads := map[*ast.CompositeLit]bool{}
	f.Funcs(func(fd *ast.FuncDecl) {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ReturnStmt:
				if len(n.Results) == 1 || (len(n.Results) == 2 && isNilIdent(n.Results[1])) {
					if lit, ok := n.Results[0].(*ast.CompositeLit); ok && completeConfigReadArgv(lit) {
						completeReads[lit] = true
					}
				}
			case *ast.CompositeLit:
				if isForbiddenGitConfigArgv(n) && !completeReads[n] {
					out = append(out, gitFinding{n.Pos(), "git config --local/--global/--system write"})
				}
			}
			return true
		})
	})
	return out
}

func isLookPathGit(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "LookPath" || len(call.Args) < 1 {
		return false
	}
	return stringLitIs(call.Args[0], "git") || stringLitIs(call.Args[0], "git-lfs")
}

func gitExecBinaryLiteral(call *ast.CallExpr) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	name := sel.Sel.Name
	if name != "Command" && name != "CommandContext" && name != "Run" {
		return "", false
	}
	var binArg ast.Expr
	switch name {
	case "CommandContext":
		if len(call.Args) < 2 {
			return "", false
		}
		binArg = call.Args[1]
	case "Run":
		// exec.Run(ctx, name, args, opts) or gitexec.Run(ctx, dir, args, opts)
		if len(call.Args) < 2 {
			return "", false
		}
		// Only flag when the second arg is the binary name string "git".
		binArg = call.Args[1]
	default: // Command
		if len(call.Args) < 1 {
			return "", false
		}
		binArg = call.Args[0]
	}
	if stringLitIs(binArg, "git") {
		return "git", true
	}
	if stringLitIs(binArg, "git-lfs") {
		return "git-lfs", true
	}
	return "", false
}

// isForbiddenGitConfigArgv identifies scope-flagged configuration builders.
func isForbiddenGitConfigArgv(lit *ast.CompositeLit) bool {
	hasConfig := false
	hasScope := false
	for _, elt := range lit.Elts {
		basic, ok := elt.(*ast.BasicLit)
		if !ok || basic.Kind != token.STRING {
			continue
		}
		v, err := strconv.Unquote(basic.Value)
		if err != nil {
			continue
		}
		switch v {
		case "config":
			hasConfig = true
		case "--local", "--global", "--system":
			hasScope = true
		}
	}
	return hasConfig && hasScope
}

func stringLitIs(expr ast.Expr, want string) bool {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	v, err := strconv.Unquote(lit.Value)
	return err == nil && v == want
}

// completeConfigReadArgv recognizes fixed reads with no dynamic option tail.
// Following include directives changes what is read, never what is written.
func completeConfigReadArgv(lit *ast.CompositeLit) bool {
	elts := lit.Elts
	if len(elts) > 2 && stringLitIs(elts[2], "--includes") {
		elts = append(append([]ast.Expr(nil), elts[:2]...), elts[3:]...)
	}
	if len(elts) != 3 && len(elts) != 5 {
		return false
	}
	if !stringLitIs(elts[0], "config") || !stringLitIs(elts[1], "--local") {
		return false
	}
	if len(elts) == 3 {
		return stringLitIs(elts[2], "--list") || stringLitIs(elts[2], "-l")
	}
	if stringLitIs(elts[2], "--list") && stringLitIs(elts[3], "--name-only") && stringLitIs(elts[4], "--null") {
		return true
	}
	return (stringLitIs(elts[2], "--get") || stringLitIs(elts[2], "--get-regexp")) && stringLitIs(elts[3], "--")
}

func isNilIdent(expr ast.Expr) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == "nil"
}

const gitexecPkg = "github.com/lycaon/lycaon/internal/gitexec"

var gitArgv = []invariants.Invariant{{
	Name:    "git-argv-keeps-caller-values-out-of-option-positions",
	Claim:   "A caller value never lands where git parses options: it follows a flag, a constant prefix, or gitargv.EndOfOptions.",
	Anchors: []invariants.Anchor{invariants.Func("internal/gitexec", "Run"), invariants.Decl("internal/gitargv", "EndOfOptions")},
	Check: func(r *invariants.Run) {
		gitRun := invariants.Identity{Pkg: gitexecPkg, Name: "Run"}
		checked := 0
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/git" }, "internal/git") {
			r.CallsTo(f, f.Syntax(), invariants.ReportUse("gitexec.Run used as a value, its arguments cannot be checked"), func(call *ast.CallExpr, _ invariants.Identity) {
				if len(call.Args) < 3 {
					return
				}
				lit, ok := call.Args[2].(*ast.CompositeLit)
				if !ok {
					return
				}
				checked++
				terminated := false
				for i, elt := range lit.Elts {
					if isArgvTerminator(r, f, elt) {
						terminated = true
						continue
					}
					if argvConstant(elt) || terminated || leftmostIsStringConstant(elt) || i > 0 && argvFlagLiteral(lit.Elts[i-1]) {
						continue
					}
					r.ReportAt(elt.Pos(), f.Site(elt.Pos()), "caller value in an option position; insert gitargv.EndOfOptions before it")
				}
			}, gitRun)
		}
		r.Expect(checked, "inline gitexec.Run argv in internal/git")
	},
}}

// isArgvTerminator reports gitargv.EndOfOptions or a literal "--".
func isArgvTerminator(r *invariants.Run, f *invariants.GoFile, e ast.Expr) bool {
	if value, ok := invariants.LiteralString(e); ok {
		return value == "--"
	}
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "EndOfOptions" {
		return false
	}
	id, ok := r.Qualified(f, sel)
	return ok && id.Is("github.com/lycaon/lycaon/internal/gitargv", "EndOfOptions")
}

// argvConstant reports a plain string constant element.
func argvConstant(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	return ok && lit.Kind == token.STRING
}

func argvFlagLiteral(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	return strings.HasPrefix(strings.Trim(lit.Value, `"`), "-")
}

func leftmostIsStringConstant(e ast.Expr) bool {
	for {
		bin, ok := e.(*ast.BinaryExpr)
		if !ok || bin.Op != token.ADD {
			return argvConstant(e)
		}
		e = bin.X
	}
}

func checkPrivateGitBinding(r *invariants.Run) {
	const dir = "internal/layeredfs/privategit"
	const pkg = "github.com/lycaon/lycaon/" + dir
	uses := 0
	for _, f := range r.GoFiles(invariants.Production, ".") {
		if f.Dir == dir {
			continue
		}
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			fn := f.EnclosingFunc(ref.Pos)
			if ref.Use == invariants.RefCall && f.Dir == "internal/tools" && fn != nil && invariants.FuncName(fn) == "PrepareGitView" {
				uses++
				args := ref.Node.(*ast.CallExpr).Args
				if len(args) > 0 {
					if sel, ok := args[len(args)-1].(*ast.SelectorExpr); ok && sel.Sel.Name == "WorkerBranchID" {
						return
					}
				}
			}
			r.ReportAt(ref.Pos, f.Site(ref.Pos), "prepare private Git through tools.PrepareGitView with the recorded worker branch")
		}, invariants.Identity{Pkg: pkg, Name: "PrepareManagerViewOperation"}, invariants.Identity{Pkg: pkg, Name: "PrepareViewGitOperation"})
	}
	r.Expect(uses, "private Git preparation through the worker branch binding")
}
