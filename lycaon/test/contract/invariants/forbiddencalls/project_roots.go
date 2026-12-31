package forbiddencalls

import (
	"errors"
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var projectRoots = []invariants.Invariant{{
	Name:    "tools-join-no-single-root",
	Claim:   "Tools address files through the resolver hub, which joins every project root with a validated relative path.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/tools/projectpaths/projectpaths.go"), invariants.Func("internal/tools", "ToolContext.ActiveRootPath")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/tools/native/gitcmd/file_entries.go:entryAbs:direct-return", Reason: "git index entries are relative to the repository resolved from the reached directory, -C included"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/tools") {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Join" || len(call.Args) < 2 {
					return
				}
				base := exprString(call.Args[0])
				switch {
				case strings.Contains(base, "projectDir") || strings.Contains(base, "ProjectDir") || base == "root":
					key := f.Site(call.Pos())
					if singleReturn(f, call) {
						key += ":direct-return"
					}
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "joins the single root %s; resolve through projectpaths", base)
				case strings.Contains(base, "ActiveRootPath"):
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "joins ActiveRootPath; resolve through projectpaths")
				}
			})
		}
	},
}, {
	Name:  "worker-reads-no-registered-project-roots",
	Claim: "A worker's job runs in the folders recorded on it, so worker code neither reads the project's list for it nor maps worktrees again.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/worker", "TaskRootRefs"),
		invariants.Func("internal/project", "RootRefsFrom"),
		invariants.Func("internal/project", "ObservationRoots"),
		invariants.Func("internal/project", "Project.SourceRoots"),
		invariants.Func("internal/project", "SubstituteWorktreeRoots"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/worker/workspace_roots.go:TaskRootRefs", Reason: "a job outside a chat without recorded folders runs in those of its project"},
		{Call: "check", Finding: "violation", Key: "internal/worker/chat_folders.go:ChatFolders.describe", Reason: "tells whether a refused folder is one of the project's own"},
		{Call: "check", Finding: "violation", Key: "internal/worker/chat_folders.go:ChatFolders.current", Reason: "compares the recorded folders of a job outside a chat with where they are now"},
	},
	Check: func(r *invariants.Run) {
		forbidden := map[string]bool{
			"RootRefsFrom":            true,
			"ObservationRoots":        true,
			"SourceRoots":             true,
			"SubstituteWorktreeRoots": true,
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/worker") {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !forbidden[sel.Sel.Name] {
					return
				}
				id := invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}
				if sel.Sel.Name == "RootRefsFrom" && r.Exempt(id) {
					return
				}
				r.ReportAt(call.Pos(), id, "calls %s inside internal/worker; read the job's recorded roots via TaskRootRefs", sel.Sel.Name)
			})
		}
	},
}, {
	// The rule reads literals under internal that name their type and their
	// fields. It does not see a request that is filled after its literal, nor
	// whether the folder is the right one.
	Name:  "a-command-names-the-folder-it-works-in",
	Claim: "A folder can move while a command runs in it, so whoever starts a command names the attached folder and not only the directory; the removal of the folder finds its commands by that name.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/hostcmd", "Request.RootID"),
		invariants.Decl("internal/bgprocess", "ProgramJobSpec.Folder"),
	},
	Check: func(r *invariants.Run) {
		reportFieldWithoutItsPair(r, fieldPair{
			dir: "internal/hostcmd", typeName: "Request", with: "ProjectDir", needs: "RootID",
			message: "starts a command without the attached folder it works in; take it from ToolContext.FolderID",
		})
		reportFieldWithoutItsPair(r, fieldPair{
			dir: "internal/bgprocess", typeName: "ProgramJobSpec", with: "SessionID", needs: "Folder",
			message: "starts a program without the attached folder it works in",
		})
	},
}, {
	Name:  "lane-base-from-worker-dependencies",
	Claim: "The base of a worker's lane is the one in worker_dependencies; only the checks of a start request read base_overlay_id.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workerlane", "Service.FactsFor"),
		invariants.GoPath("internal/worker/worker_lanes.go"),
		invariants.GoPath("internal/worker/promote_output.go"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/worker/task_worker.go:resolveTaskBaseResultID", Reason: "Start-request reader translating caller base_overlay_id into worker_dependencies"},
		{Call: "check", Finding: "violation", Key: "internal/worker/task_worker.go:checkTaskBaseFolders", Reason: "Start-request check of the folders behind base_overlay_id"},
		{Call: "check", Finding: "violation", Key: "internal/worker/session_page.go:validatePrerequisites", Reason: "Start-request validation rejecting after_workers alongside base_overlay_id"},
		{Call: "check", Finding: "violation", Key: "internal/worker/task_worker.go:roundFocus", Reason: "carries the scope of the last round into the next one"},
		{Call: "check", Finding: "violation", Key: "internal/worker/settlement_continuation.go:buildContinuationTask", Reason: "clears the base of a first round for the next one"},
		{Call: "check", Finding: "violation", Key: "internal/worker/stacked_parent.go:(*BranchService).stackedParentCheckpoint", Reason: "a job outside a worker's rounds has no recorded dependency"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/workerlane", "internal/worker") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "BaseOverlayID" {
					id := invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}
					if r.Exempt(id) {
						return true
					}
					r.ReportAt(sel.Pos(), id, "reads BaseOverlayID outside start-request validation; read the recorded base from worker_dependencies")
				}
				return true
			})
		}
	},
}}

// exprString spells an identifier, selector or method-call chain.
func exprString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			return exprString(sel.X) + "." + sel.Sel.Name + "()"
		}
	case *ast.SelectorExpr:
		return exprString(v.X) + "." + v.Sel.Name
	}
	return ""
}

// singleReturn reports call as the whole body of its function:
// `return call`.
func singleReturn(f *invariants.GoFile, call *ast.CallExpr) bool {
	fn := f.EnclosingFunc(call.Pos())
	if fn == nil || len(fn.Body.List) != 1 {
		return false
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && ret.Results[0] == call
}

var evidenceSubstrate = []invariants.Invariant{{
	Name:    "one-runtime-evidence-record",
	Claim:   "Runtime evidence has one record type: rows carrying observed handles or typed gate outcomes.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/evidence", "Record"), invariants.Func("internal/evidence", "Resolve")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/evidence/record.go", Reason: "declares the shared runtime evidence record used by every producer"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if spec, ok := n.(*ast.TypeSpec); ok && RuntimeEvidenceRecord(spec) {
					r.ReportAt(spec.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "a second runtime evidence Record; use internal/evidence")
				}
				return true
			})
		}
	},
}}

// RuntimeEvidenceRecord reports a Record struct carrying an observed handle
// or a typed gate outcome. A manifest persistence Record shares only the name.
func RuntimeEvidenceRecord(spec *ast.TypeSpec) bool {
	st, ok := spec.Type.(*ast.StructType)
	if spec.Name.Name != "Record" || !ok {
		return false
	}
	for _, field := range st.Fields.List {
		for _, name := range field.Names {
			if name.Name == "Handle" || name.Name == "GateType" {
				return true
			}
		}
	}
	return false
}

// ecosystemDirectoryNames must not decide project traversal.
var ecosystemDirectoryNames = map[string]bool{
	"node_modules": true, "bower_components": true, "vendor": true,
	"dist": true, "build": true, "out": true, "target": true, "bin": true,
	"obj": true, ".next": true, ".nuxt": true, ".turbo": true, ".parcel-cache": true,
	".cache": true, "__pycache__": true, ".venv": true, "venv": true,
	"site-packages": true, ".gradle": true, ".tox": true, "Pods": true,
	"coverage": true, ".pytest_cache": true, ".mypy_cache": true,
}

var projectWalk = []invariants.Invariant{{
	Name:    "project-walk-names-no-ecosystem-directories",
	Claim:   "Walk eligibility is decided by path facts: sandbox.ShouldSkipDir prunes VCS and engine metadata by path segment and budgets bound the rest.",
	Anchors: []invariants.Anchor{invariants.Func("internal/sandbox", "ShouldSkipDir")},
	Check: func(r *invariants.Run) {
		dirs := []string{"internal/repochange", "internal/sourcefeed", "internal/session", "internal/sandbox", "internal/workspace", "internal/project"}
		for _, f := range r.GoFiles(invariants.Production, dirs...) {
			subjects := ecosystemLiteralSubjects(r, f)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := ecosystemLiteral(n)
				if !ok {
					return true
				}
				subject, compared := subjects[lit.Pos()]
				if compared {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "compares %s against %s; prune with sandbox.ShouldSkipDir", lit.Value, subject)
				} else {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "names %s; prune with sandbox.ShouldSkipDir and bound the rest by budget", lit.Value)
				}
				return true
			})
		}
	},
}, {
	Name:  "session-has-no-workflow-type-assertions",
	Claim: "Session code reaches workflow capabilities through their typed port.",
	Anchors: []invariants.Anchor{invariants.AnchorFunc("a workflows field in internal/session", func(c *invariants.Corpus) error {
		return anyProductionSelector(c, "internal/session", "workflows")
	})},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/session") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if assertion, ok := n.(*ast.TypeAssertExpr); ok {
					if field, ok := assertion.X.(*ast.SelectorExpr); ok && field.Sel.Name == "workflows" {
						r.ReportAt(assertion.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(assertion.Pos())}, "type-asserts workflows; use the typed port")
					}
				}
				return true
			})
		}
	},
}}

// ecosystemLiteralSubjects maps each ecosystem literal in a comparison to
// the source of what it is compared against.
func ecosystemLiteralSubjects(r *invariants.Run, f *invariants.GoFile) map[token.Pos]string {
	render := func(node ast.Node) string {
		if node == nil {
			return ""
		}
		return f.Source(r.Go(), node)
	}
	out := map[token.Pos]string{}
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SwitchStmt:
			for _, stmt := range node.Body.List {
				for _, expr := range stmt.(*ast.CaseClause).List {
					if lit, ok := ecosystemLiteral(expr); ok {
						out[lit.Pos()] = render(node.Tag)
					}
				}
			}
		case *ast.BinaryExpr:
			if node.Op != token.EQL && node.Op != token.NEQ {
				return true
			}
			if lit, ok := ecosystemLiteral(node.X); ok {
				out[lit.Pos()] = render(node.Y)
			}
			if lit, ok := ecosystemLiteral(node.Y); ok {
				out[lit.Pos()] = render(node.X)
			}
		}
		return true
	})
	return out
}

func ecosystemLiteral(node ast.Node) (*ast.BasicLit, bool) {
	lit, ok := node.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return nil, false
	}
	value, err := strconv.Unquote(lit.Value)
	return lit, err == nil && ecosystemDirectoryNames[value]
}

// anyProductionSelector anchors on a selector name used below dir.
func anyProductionSelector(c *invariants.Corpus, dir, name string) error {
	for _, f := range c.Go().Files() {
		if f.IsTest || !invariants.Under(f, dir) {
			continue
		}
		found := false
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			found = found || ok && sel.Sel.Name == name
			return !found
		})
		if found {
			return nil
		}
	}
	return errors.New("no selector named " + name + " below " + dir)
}
