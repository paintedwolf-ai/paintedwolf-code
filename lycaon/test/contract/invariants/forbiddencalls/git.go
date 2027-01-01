package forbiddencalls

import (
	"go/ast"
	"go/token"
	"slices"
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
}, {
	Name:  "private-git-uses-the-recorded-branch",
	Claim: "Outside its package, private Git is prepared only through tools.PrepareGitView, for the worker branch recorded on the call.",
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

const (
	gitstatePkg = "github.com/lycaon/lycaon/internal/gitstate"
	gitPkg      = "github.com/lycaon/lycaon/internal/git"
)

var gitChanges = []invariants.Invariant{{
	// A change that a stopped request could interrupt would leave a state no
	// one asked for. The compiler asks a changing command for an Effect; this
	// covers what it cannot see.
	Name:  "git-changes-finish-once-begun",
	Claim: "Every repository mutation begins through gitstate.BeginMutation, uses its effect rather than the request context, and never runs a changing Git command as a read.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitstate", "BeginMutation"), invariants.Func("internal/gitstate", "Rehearse"),
		invariants.Func("internal/gitlease", "Repository"), invariants.Func("internal/gitexec", "Change"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/git:prepareLeasedOperation", Reason: "reads for the review; apply makes the change"},
		{Call: "check", Finding: "violation", Key: "internal/git/operation.go:(*preparedOperation).validateOutsideApply", Reason: "validates repository state before apply; apply makes the change"},
		{Call: "check", Finding: "violation", Key: "internal/git:prepareRestoreReview", Reason: "reads and prepares files beside the checkout; Restore makes the change"},
		{Call: "check", Finding: "violation", Key: "internal/git:restoreReview.restoreScope", Reason: "reads the source commit into a private index; Restore makes the change"},
		{Call: "check", Finding: "violation", Key: "internal/git:restoreReview.checkoutSource", Reason: "writes the source files to a private temporary directory; Restore makes the change"},
		{Call: "check", Finding: "violation", Key: "internal/git:prepareOperation", Reason: "rehearses in a private copy of the repository"},
		{Call: "check", Finding: "violation", Key: "internal/git:gitBranchManager.PushRef", Reason: "a push changes nothing here and stops with the request"},
		{Call: "check", Finding: "violation", Key: "internal/git:Manager.FetchPull", Reason: "a fetch stops with the request; Operate takes what it brought"},
		{Call: "check", Finding: "violation", Key: "internal/git:Manager.NetworkCommand", Reason: "transfers stop with the request"},
		{Call: "check", Finding: "violation", Key: "internal/git:CloneCommand", Reason: "a stopped clone says what became of the folder it claimed"},
	},
	Check: func(r *invariants.Run) {
		lease := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/gitlease", Name: "Repository"},
			{Pkg: "github.com/lycaon/lycaon/internal/gitlease", Name: "Path"},
		}
		begin := invariants.Identity{Pkg: gitstatePkg, Name: "BeginMutation"}
		rehearse := invariants.Identity{Pkg: gitstatePkg, Name: "Rehearse"}
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/git" }, "internal/git") {
			f.Funcs(func(fn *ast.FuncDecl) {
				var leased, rehearsed token.Pos
				begins := false
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) { leased = ref.Pos }, lease...)
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) { rehearsed = ref.Pos }, rehearse)
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					begins = true
					if pos := requestUsedAfter(fn, ref); pos.IsValid() {
						r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "uses the request's context after the change has begun; use its effect")
					}
				}, begin)
				exempt := (leased.IsValid() && !begins || rehearsed.IsValid()) && r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Dir + ":" + invariants.FuncName(fn)})
				if leased.IsValid() && !begins && !exempt {
					r.ReportAt(leased, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(leased)}, "leases a repository without beginning its change through gitstate.BeginMutation")
				}
				if rehearsed.IsValid() && !exempt {
					r.ReportAt(rehearsed, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(rehearsed)}, "takes a rehearsal's effect; a change to a repository begins through gitstate.BeginMutation")
				}
				for door, first := range gitReadDoors {
					r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
						call, ok := ref.Node.(*ast.CallExpr)
						if !ok || len(call.Args) <= first {
							return
						}
						if words := argvWords(fn, call.Args[first:]); len(words) > 0 && !readsOnly(words) {
							r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "runs git %s as a read; a change takes its effect through gitexec.Change", words[0])
						}
					}, door)
				}
			})
		}
	},
}, {
	// Git replaces an ignored file without asking, and no commit holds it. The
	// check is a call of its own, so an operation could begin without it.
	Name:  "git-changes-ask-for-ignored-files",
	Claim: "Every Git mutation that can write files in the working tree checks refuseReplacingIgnored before modifying the folder.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitstate", "BeginMutation"), invariants.Func("internal/git", "refuseReplacingIgnored"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/git:gitCommitManager.Commit", Reason: "its commit takes arguments built elsewhere; it writes the index and the branch"},
		{Call: "check", Finding: "violation", Key: "internal/git:gitBranchManager.CreateBranch", Reason: "checks out the current commit under a new name, so no file changes"},
		{Call: "check", Finding: "violation", Key: "internal/git:gitBranchManager.InitCommand", Reason: "its arguments are built step by step; init writes only the new Git folder"},
		{Call: "check", Finding: "violation", Key: "internal/git:gitBranchManager.AddWorktree", Reason: "its arguments are built elsewhere; Git refuses a target folder that holds anything"},
		{Call: "check", Finding: "violation", Key: "internal/git:gitBranchManager.RemoveWorktree", Reason: "deletes the folder with the ignored files in it; docs/git.md names it as the exception"},
		{Call: "check", Finding: "violation", Key: "internal/git:changeBisect", Reason: "runs the change it is given; both callers write only session files and refs"},
	},
	Check: func(r *invariants.Run) {
		begin := invariants.Identity{Pkg: gitstatePkg, Name: "BeginMutation"}
		ask := invariants.Identity{Pkg: gitPkg, Name: "refuseReplacingIgnored"}
		files := r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/git" }, "internal/git")
		functions := map[string][]folderFunction{}
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				functions[fn.Name.Name] = append(functions[fn.Name.Name], folderFunctionOf(r, f, fn))
			})
		}
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				var begun token.Pos
				asks := false
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) { begun = ref.Pos }, begin)
				r.RefsTo(f, fn.Body, func(invariants.Reference) { asks = true }, ask)
				if begun.IsValid() && !asks && mayWriteFolder(functions, fn.Name.Name) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Dir + ":" + invariants.FuncName(fn)}) {
					r.ReportAt(begun, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(begun)}, "begins a change that can write files in the folder without refuseReplacingIgnored")
				}
			})
		}
	},
}}

// gitChangeDoors run a changing command, by the position of their argv.
var gitChangeDoors = map[invariants.Identity]int{
	{Pkg: gitexecPkg, Name: "Change"}:   2,
	{Pkg: gitexecPkg, Name: "ChangeTo"}: 2,
	{Pkg: gitPkg, Name: "changeGit"}:    3,
}

// gitLeavesFolder are the changing subcommands that write no file into the
// folder they run in.
var gitLeavesFolder = []string{
	"add", "commit", "commit-tree", "hash-object", "read-tree", "symbolic-ref", "update-index", "update-ref", "worktree",
}

type folderFunction struct {
	writes bool
	calls  []string
}

// folderFunctionOf reads whether a function itself can write files in the
// folder, and the names it calls. A command it cannot read, or a change it is
// handed, counts as one that can.
func folderFunctionOf(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) folderFunction {
	var out folderFunction
	handed := map[string]bool{}
	for _, field := range fn.Type.Params.List {
		if _, ok := field.Type.(*ast.FuncType); ok {
			for _, name := range field.Names {
				handed[name.Name] = true
			}
		}
	}
	for door, first := range gitChangeDoors {
		r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
			call, ok := ref.Node.(*ast.CallExpr)
			if !ok || len(call.Args) <= first {
				out.writes = true
				return
			}
			words := argvWords(fn, call.Args[first:])
			out.writes = out.writes || len(words) == 0 || !slices.Contains(gitLeavesFolder, words[0]) || slices.Equal(words, []string{"worktree", "remove"})
		}, door)
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if name, ok := call.Fun.(*ast.Ident); ok {
			out.calls = append(out.calls, name.Name)
			out.writes = out.writes || handed[name.Name]
		}
		return true
	})
	return out
}

func mayWriteFolder(functions map[string][]folderFunction, name string) bool {
	seen := map[string]bool{"changeGit": true}
	queue := []string{name}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		if seen[next] {
			continue
		}
		seen[next] = true
		for _, fn := range functions[next] {
			if fn.writes {
				return true
			}
			queue = append(queue, fn.calls...)
		}
	}
	return false
}

// gitReadDoors run a command under any context, by the position of their argv.
var gitReadDoors = map[invariants.Identity]int{
	{Pkg: gitexecPkg, Name: "Run"}:        2,
	{Pkg: gitexecPkg, Name: "RunTo"}:      2,
	{Pkg: gitexecPkg, Name: "RunRecords"}: 2,
	{Pkg: gitPkg, Name: "restoreGit"}:     3,
	{Pkg: gitPkg, Name: "gitPaths"}:       2,
	{Pkg: gitPkg, Name: "bisectLines"}:    2,
}

// gitReads are the subcommands that leave a repository as it is, with the word
// that makes a subcommand one where it has other forms. Transfers are here
// because they stop with the request.
var gitReads = map[string][]string{
	"blame": nil, "cat-file": nil, "check-attr": nil, "check-ignore": nil, "check-ref-format": nil, "config": nil, "diff": nil,
	"diff-files": nil, "diff-index": nil, "diff-tree": nil, "for-each-ref": nil, "hash-object": {"--stdin-paths"}, "log": nil, "ls-files": nil, "ls-tree": nil,
	"merge-base": nil, "merge-file": nil, "merge-tree": nil, "rev-list": nil, "rev-parse": nil, "show": nil, "show-ref": nil,
	"status": nil, "write-tree": nil,
	"clone": nil, "fetch": nil, "ls-remote": nil, "push": nil,
	"branch": {"--show-current"}, "reflog": {"show"}, "symbolic-ref": {"-q", "--quiet"}, "worktree": {"list"},
}

func readsOnly(words []string) bool {
	forms, known := gitReads[words[0]]
	if !known {
		return false
	}
	return forms == nil || slices.ContainsFunc(words[1:], func(word string) bool { return slices.Contains(forms, word) })
}

// argvWords are the literal words of a command, subcommand first. An argv the
// function only passes on has none.
func argvWords(fn *ast.FuncDecl, args []ast.Expr) []string {
	if id, ok := args[0].(*ast.Ident); ok {
		args = nil
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok || args != nil || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
				return true
			}
			if name, ok := assign.Lhs[0].(*ast.Ident); ok && name.Name == id.Name {
				args = assign.Rhs
			}
			return true
		})
		if args == nil {
			return nil
		}
	}
	for {
		call, ok := args[0].(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			break
		}
		args = call.Args
	}
	if lit, ok := args[0].(*ast.CompositeLit); ok {
		args = lit.Elts
	}
	var words []string
	for _, arg := range args {
		word, ok := stringLit(arg)
		if ok && (len(words) > 0 || !strings.HasPrefix(word, "-")) {
			words = append(words, word)
		}
	}
	return words
}

func stringLit(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}

// requestUsedAfter finds the context a change was begun with in what follows.
func requestUsedAfter(fn *ast.FuncDecl, begin invariants.Reference) (used token.Pos) {
	call, ok := begin.Node.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 {
		return begin.Pos
	}
	request, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return token.NoPos
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == request.Name && id.Pos() > call.End() && !used.IsValid() {
			used = id.Pos()
		}
		return true
	})
	return used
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
			r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "prepare private Git through tools.PrepareGitView with the recorded worker branch")
		}, invariants.Identity{Pkg: pkg, Name: "PrepareManagerViewOperation"}, invariants.Identity{Pkg: pkg, Name: "PrepareViewGitOperation"})
	}
	r.Expect(uses, "private Git preparation through the worker branch binding")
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
