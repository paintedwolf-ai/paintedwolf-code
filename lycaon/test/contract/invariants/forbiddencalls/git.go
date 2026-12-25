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
	// Every git subprocess goes through gitexec: no PATH lookup, no fixed
	// binary path, no direct exec, and no scoped config writes.
	Name:    "git-one-door",
	Anchors: []invariants.Anchor{invariants.Package("internal/gitexec")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if invariants.Under(f, "test/contract/invariants") {
				continue
			}
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.Contains(value, "/usr/bin/git") {
					r.ReportAt(lit.Pos(), "literal /usr/bin/git")
				}
			})
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			for _, finding := range scanGitOneDoor(f, invariants.Under(f, "internal/gitexec")) {
				r.ReportAt(finding.pos, "%s", finding.what)
			}
		}
	},
}}

type gitFinding struct {
	pos  token.Pos
	what string
}

func scanGitOneDoor(f *invariants.GoFile, inGitexec bool) []gitFinding {
	var out []gitFinding
	invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
		if isLookPathGit(call) {
			out = append(out, gitFinding{call.Pos(), `LookPath("git")`})
		} else if bin, ok := gitExecBinaryLiteral(call); ok && !inGitexec {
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
	Name: "git-changes-finish-once-begun",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitstate", "BeginMutation"), invariants.Func("internal/gitstate", "Rehearse"),
		invariants.Func("internal/gitlease", "Repository"), invariants.Func("internal/gitexec", "Change"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/git:prepareLeasedOperation", Reason: "reads for the review; apply makes the change"},
		{Key: "internal/git:prepareRestoreReview", Reason: "reads and prepares files beside the checkout; Restore makes the change"},
		{Key: "internal/git:restoreReview.prepareFiles", Reason: "rehearses before/after trees in a private temporary directory; Restore makes the change"},
		{Key: "internal/git:prepareOperation", Reason: "rehearses in a private copy of the repository"},
		{Key: "internal/git:gitBranchManager.PushRef", Reason: "a push changes nothing here and stops with the request"},
		{Key: "internal/git:Manager.FetchPull", Reason: "a fetch stops with the request; Operate takes what it brought"},
		{Key: "internal/git:Manager.NetworkCommand", Reason: "transfers stop with the request"},
		{Key: "internal/git:CloneCommand", Reason: "a stopped clone says what became of the folder it claimed"},
		{Key: "internal/git:gitBranchManager.Clone", Reason: "a stopped clone leaves no repository behind"},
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
						r.ReportAt(pos, "uses the request's context after the change has begun; use its effect")
					}
				}, begin)
				exempt := (leased.IsValid() && !begins || rehearsed.IsValid()) && r.Exempt(f.Dir+":"+invariants.FuncName(fn))
				if leased.IsValid() && !begins && !exempt {
					r.ReportAt(leased, "leases a repository without beginning its change through gitstate.BeginMutation")
				}
				if rehearsed.IsValid() && !exempt {
					r.ReportAt(rehearsed, "takes a rehearsal's effect; a change to a repository begins through gitstate.BeginMutation")
				}
				for door, first := range gitReadDoors {
					r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
						call, ok := ref.Node.(*ast.CallExpr)
						if !ok || len(call.Args) <= first {
							return
						}
						if words := argvWords(fn, call.Args[first:]); len(words) > 0 && !readsOnly(words) {
							r.ReportAt(ref.Pos, "runs git %s as a read; a change takes its effect through gitexec.Change", words[0])
						}
					}, door)
				}
			})
		}
	},
}, {
	// Git replaces an ignored file without asking, and no commit holds it. The
	// check is a call of its own, so an operation could begin without it.
	Name: "git-changes-ask-for-ignored-files",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitstate", "BeginMutation"), invariants.Func("internal/git", "refuseReplacingIgnored"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/git:gitCommitManager.Commit", Reason: "its commit takes arguments built elsewhere; it writes the index and the branch"},
		{Key: "internal/git:gitBranchManager.CreateBranch", Reason: "checks out the current commit under a new name, so no file changes"},
		{Key: "internal/git:gitBranchManager.InitCommand", Reason: "its arguments are built step by step; init writes only the new Git folder"},
		{Key: "internal/git:gitBranchManager.AddWorktree", Reason: "its arguments are built elsewhere; Git refuses a target folder that holds anything"},
		{Key: "internal/git:gitBranchManager.RemoveWorktree", Reason: "deletes the folder with the ignored files in it; docs/git.md names it as the exception"},
		{Key: "internal/git:changeBisect", Reason: "runs the change it is given; both callers write only session files and refs"},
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
				if begun.IsValid() && !asks && mayWriteFolder(functions, fn.Name.Name) && !r.Exempt(f.Dir+":"+invariants.FuncName(fn)) {
					r.ReportAt(begun, "begins a change that can write files in the folder without refuseReplacingIgnored")
				}
			})
		}
	},
}, {
	// Git deletes a tracked LFS file whose content it cannot fetch before
	// failing. Every checkout-writing mutation must pre-fetch required large
	// files before BeginMutation.
	Name: "git-changes-bring-large-files",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitstate", "BeginMutation"), invariants.Func("internal/git", "bringLargeFiles"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/git:gitCommitManager.Commit", Reason: "writes the index and branch, never checks out files"},
		{Key: "internal/git:gitBranchManager.CreateBranch", Reason: "checks out the current commit under a new name, so no file changes"},
		{Key: "internal/git:gitBranchManager.InitCommand", Reason: "init writes only the new Git folder"},
		{Key: "internal/git:gitBranchManager.RemoveWorktree", Reason: "removes a worktree directory, never checks out files"},
		{Key: "internal/git:changeBisect", Reason: "writes only bisect session files and refs"},
		{Key: "internal/git:preparedOperation.apply", Reason: "agent operations leave large files as pointers and refuse operations that would write LFS files"},
	},
	Check: func(r *invariants.Run) {
		begin := invariants.Identity{Pkg: gitstatePkg, Name: "BeginMutation"}
		bring := invariants.Identity{Pkg: gitPkg, Name: "bringLargeFiles"}
		files := r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/git" }, "internal/git")
		functions := map[string][]folderFunction{}
		brings := map[string]bool{"bringLargeFiles": true}
		callNames := map[string][]string{}
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				functions[fn.Name.Name] = append(functions[fn.Name.Name], folderFunctionOf(r, f, fn))
				r.RefsTo(f, fn.Body, func(invariants.Reference) { brings[fn.Name.Name] = true }, bring)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if name := calledFuncName(call.Fun); name != "" {
						callNames[fn.Name.Name] = append(callNames[fn.Name.Name], name)
					}
					return true
				})
			})
		}
		for changed := true; changed; {
			changed = false
			for caller, callees := range callNames {
				if brings[caller] {
					continue
				}
				for _, callee := range callees {
					if brings[callee] {
						brings[caller] = true
						changed = true
						break
					}
				}
			}
		}
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				var begun token.Pos
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					if !begun.IsValid() || ref.Pos < begun {
						begun = ref.Pos
					}
				}, begin)
				if !begun.IsValid() || !mayWriteFolder(functions, fn.Name.Name) {
					return
				}
				fetchedBefore := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if call.Pos() < begun && brings[calledFuncName(call.Fun)] {
						fetchedBefore = true
					}
					return true
				})
				if !fetchedBefore && !r.Exempt(f.Dir+":"+invariants.FuncName(fn)) {
					r.ReportAt(begun, "begins a change that can write files in the folder without fetching large files before BeginMutation")
				}
			})
		}
	},
}}

func calledFuncName(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	default:
		return ""
	}
}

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
		word, ok := invariants.StringLit(arg)
		if ok && (len(words) > 0 || !strings.HasPrefix(word, "-")) {
			words = append(words, word)
		}
	}
	return words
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
	// A caller value never lands where git parses options: it follows a
	// flag, a constant prefix, or gitargv.EndOfOptions.
	Name:    "git-argv-keeps-caller-values-out-of-option-positions",
	Anchors: []invariants.Anchor{invariants.Func("internal/gitexec", "Run"), invariants.Decl("internal/gitargv", "EndOfOptions")},
	Check: func(r *invariants.Run) {
		gitRun := invariants.Identity{Pkg: gitexecPkg, Name: "Run"}
		checked := 0
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/git" }, "internal/git") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					r.ReportAt(ref.Pos, "gitexec.Run used as a value; its arguments cannot be checked")
					return
				}
				call := ref.Node.(*ast.CallExpr)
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
					r.ReportAt(elt.Pos(), "caller value in an option position; insert gitargv.EndOfOptions before it")
				}
			}, gitRun)
		}
		r.Expect(checked, "inline gitexec.Run argv in internal/git")
	},
}}

// isArgvTerminator reports gitargv.EndOfOptions or a literal "--".
func isArgvTerminator(r *invariants.Run, f *invariants.GoFile, e ast.Expr) bool {
	if value, ok := invariants.StringLit(e); ok {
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
