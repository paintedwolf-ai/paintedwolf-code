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
		{Call: "check", Finding: "violation", Key: "test/contract/invariants/forbiddencalls/git.go:<package>", Reason: "the check names the forbidden path to detect and report it"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.Contains(value, "/usr/bin/git") {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "literal /usr/bin/git")
				}
			})
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			for _, finding := range scanGitOneDoor(f) {
				r.ReportAt(finding.pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(finding.pos)}, "%s", finding.what)
			}
		}
	},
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
					r.ReportAt(elt.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(elt.Pos())}, "caller value in an option position; insert gitargv.EndOfOptions before it")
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

var gitListingStreams = []invariants.Invariant{{
	Name:  "git-listing-commands-stream-output",
	Claim: "A Git command whose output grows with the repository is read as a stream, because gitexec.Run cuts output at a limit.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitexec", "Run"),
		invariants.Func("internal/gitexec", "RunLines"),
		invariants.Func("internal/gitexec", "RunTo"),
	},
	Check: func(r *invariants.Run) {
		gitRun := invariants.Identity{Pkg: gitexecPkg, Name: "Run"}
		checked := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/testutil") {
				continue
			}
			f.Funcs(func(fd *ast.FuncDecl) {
				if fd.Body == nil {
					return
				}
				locals := localStringSlices(fd.Body)
				r.RefsTo(f, fd.Body, func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) < 3 {
						return
					}
					tokens := gitArgvTokens(call.Args[2], locals)
					if len(tokens) == 0 {
						return
					}
					checked++
					if reason := forbiddenBufferedGitListing(tokens); reason != "" {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s must stream via gitexec.RunLines, gitexec.RunRecords, or gitexec.RunTo", reason)
					}
				}, gitRun)
			})
		}
		r.Expect(checked, "gitexec.Run calls with inspectable argv")
	},
}}

func localStringSlices(body *ast.BlockStmt) map[string][]string {
	locals := map[string][]string{}
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		id, ok := assign.Lhs[0].(*ast.Ident)
		if !ok {
			return true
		}
		if toks := extractSliceTokens(assign.Rhs[0], locals); len(toks) > 0 {
			locals[id.Name] = toks
		}
		return true
	})
	return locals
}

func gitArgvTokens(expr ast.Expr, locals map[string][]string) []string {
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		return locals[id.Name]
	}
	return extractSliceTokens(expr, locals)
}

func extractSliceTokens(expr ast.Expr, locals map[string][]string) []string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CompositeLit:
		var out []string
		for _, elt := range e.Elts {
			if s, ok := stringExprPrefix(elt); ok {
				out = append(out, s)
			}
		}
		return out
	case *ast.CallExpr:
		id, ok := e.Fun.(*ast.Ident)
		if !ok || id.Name != "append" || len(e.Args) == 0 {
			return nil
		}
		var out []string
		out = append(out, gitArgvTokens(e.Args[0], locals)...)
		for _, arg := range e.Args[1:] {
			if s, ok := stringExprPrefix(arg); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func stringExprPrefix(expr ast.Expr) (string, bool) {
	if s, ok := invariants.LiteralString(expr); ok {
		return s, true
	}
	if bin, ok := ast.Unparen(expr).(*ast.BinaryExpr); ok && bin.Op == token.ADD {
		if s, ok := invariants.LiteralString(bin.X); ok {
			return s, true
		}
	}
	return "", false
}

func forbiddenBufferedGitListing(tokens []string) string {
	cmdIdx := -1
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok == "-C" || tok == "-c" || tok == "--git-dir" || tok == "--work-tree" {
			i++
			continue
		}
		if strings.HasPrefix(tok, "-") {
			continue
		}
		cmdIdx = i
		break
	}
	if cmdIdx < 0 {
		return ""
	}
	cmd := tokens[cmdIdx]
	rest := tokens[cmdIdx+1:]
	hasAny := func(flags ...string) bool {
		for _, tok := range rest {
			for _, f := range flags {
				if tok == f {
					return true
				}
			}
		}
		return false
	}
	hasPrefix := func(prefix string) bool {
		for _, tok := range rest {
			if strings.HasPrefix(tok, prefix) {
				return true
			}
		}
		return false
	}
	switch cmd {
	case "for-each-ref", "ls-tree", "ls-files", "ls-remote":
		return "git " + cmd
	case "rev-list":
		if hasAny("--count", "--quiet", "-q", "--bisect-vars") {
			return ""
		}
		return "unbounded git rev-list"
	case "cat-file":
		if hasPrefix("--batch") {
			return "git cat-file --batch*"
		}
	case "verify-pack":
		if hasAny("-v", "--verbose") {
			return "git verify-pack -v"
		}
	case "diff":
		if hasAny("--name-only", "--name-status") {
			return "git diff --name-only/--name-status"
		}
	}
	return ""
}
