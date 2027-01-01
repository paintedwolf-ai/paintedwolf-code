package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// testDirs hold every Go test of the module.
var testDirs = []string{"internal", "cmd", "pkg", "test"}

// canName reports whether f imports or belongs to one of pkgs, so its syntax can
// name their declarations. A syntax tree stays in memory once read, so rules over
// every test file ask this first.
func canName(f *invariants.GoFile, pkgs ...string) bool {
	return slices.ContainsFunc(pkgs, func(pkg string) bool { return f.Pkg == pkg || f.Imports(pkg) })
}

// declaresLike reports whether f's source holds one of the lower-case names, in
// any case. A file without them declares no such function.
func declaresLike(f *invariants.GoFile, names ...string) bool {
	source := strings.ToLower(string(f.Bytes()))
	return slices.ContainsFunc(names, func(name string) bool { return strings.Contains(source, name) })
}

var testInfrastructure = []invariants.Invariant{{
	Name:    "refusal-witnesses-use-source-identity",
	Claim:   "A refusal witness is selected by function and emission, so an unrelated edit that moves lines cannot change which refusal a test covers.",
	Anchors: []invariants.Anchor{invariants.Decl("test/contract/internal/rejectinventory", "Witness")},
	Check: func(r *invariants.Run) {
		const inventory = "github.com/lycaon/lycaon/test/contract/internal/rejectinventory"
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			if !f.Imports(inventory) {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				expr, ok := n.(*ast.BinaryExpr)
				if !ok {
					return true
				}
				for _, operand := range []ast.Expr{expr.X, expr.Y} {
					if sel, ok := ast.Unparen(operand).(*ast.SelectorExpr); ok && sel.Sel.Name == "Line" {
						r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}, "refusal fixture selects a source line; use its function and emission")
					}
				}
				return true
			})
		}
	},
}, {
	Name:    "goleak-through-testutil",
	Claim:   "Leak teardown and its ignore list are shared through one seam.",
	Anchors: []invariants.Anchor{invariants.Func("internal/testutil/resourceguard", "VerifyNoLeaks")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/testutil/resourceguard/leakcheck.go", Reason: "central teardown and ignore list"},
	},
	Check: func(r *invariants.Run) {
		const goleak = "go.uber.org/goleak"
		for _, f := range r.GoFiles(invariants.AnyGo, testDirs...) {
			if !canName(f, goleak) {
				continue
			}
			r.PackageRefs(f, f.Syntax(), goleak, func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "goleak.%s outside resourceguard.VerifyNoLeaks", ref.Object.Name)
			})
		}
	},
}, {
	Name:    "test-main-uses-shared-setup",
	Claim:   "Process-wide test setup lives in internal/testsetup.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/testsetup")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			if !declaresLike(f, "testmain") {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Name.Name != "TestMain" {
					return
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						switch sel.Sel.Name {
						case "LoadRegistryFromConfigRoot", "SetGuidanceRenderer", "TestingEnableBundledBinary":
							r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}, "TestMain repeats %s; route it through internal/testsetup", sel.Sel.Name)
						}
					}
					return true
				})
			})
		}
	},
}, {
	Name:    "git-fixtures-enable-the-pinned-binary",
	Claim:   "A test binary that runs the pinned Git enables it, or its fixtures resolve whatever Git the host has.",
	Anchors: []invariants.Anchor{invariants.Func("internal/testsetup/git", "Enable"), invariants.Package("internal/testutil/gittest")},
	Check: func(r *invariants.Run) {
		const gittest = "github.com/lycaon/lycaon/internal/testutil/gittest"
		gitEnable := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/testsetup/git", Name: "Enable"}
		uses, enables := map[string]token.Pos{}, map[string]bool{}
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			if !canName(f, gittest, gitEnable.Pkg) {
				continue
			}
			r.PackageRefs(f, f.Syntax(), gittest, func(ref invariants.Reference) {
				if !uses[f.Dir].IsValid() {
					uses[f.Dir] = ref.Pos
				}
			})
			for _, decl := range f.Syntax().Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name != "TestMain" || fn.Body == nil {
					continue
				}
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					if ref.Use == invariants.RefCall {
						enables[f.Dir] = true
					}
				}, gitEnable)
			}
		}
		for dir, pos := range uses {
			if !enables[dir] {
				r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: dir}, "uses Git fixtures without gittestsetup.Enable in the package TestMain")
			}
		}
	},
}, {
	Name:    "disposable-databases-use-the-fixture",
	Claim:   "Disposable test databases come from testdbfixture.",
	Anchors: []invariants.Anchor{invariants.Func("internal/db", "Open"), invariants.Package("internal/testdbfixture")},
	Exempt: directDatabaseScenarios(
		"internal/api/recovery_snapshot_baseline_test.go",
		"internal/app/recovery_boot_test.go",
		"internal/app/recovery_failed_restore_test.go",
		"internal/app/recovery_startup_protocol_test.go",
		"internal/app/persistence/upgrade_recovery_test.go",
		"internal/backup/backup_test.go",
		"internal/backup/baseline_shape_test.go",
		"internal/backup/fresh_start_test.go",
		"internal/backup/restorable_test.go",
		"internal/backup/restore_transaction_test.go",
		"internal/db/search_projection_test.go",
		"internal/db/search_sync_probe_test.go",
		"internal/project/promotion_engine_test.go",
	),
	Check: func(r *invariants.Run) {
		dbOpen := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/db", Name: "Open"}
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			if !canName(f, dbOpen.Pkg) || f.Dir == "internal/db" && f.PkgName == "db" {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use == invariants.RefCall && len(ref.Node.(*ast.CallExpr).Args) == 0 {
					return
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "direct db.Open; use testdbfixture")
			}, dbOpen)
		}
	},
}, {
	Name:  "repository-fixtures-stay-centralized",
	Claim: "Module roots, checkout roots and repository setup have one helper each.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/configlayout", "FindModuleRoot"),
		invariants.Func("internal/testutil", "CheckoutRoot"),
		invariants.Package("internal/testutil/gittest"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/git/manager_introspection_test.go:initGitRepo", Reason: "seeds the manager introspection repository"},
		{Call: "check", Finding: "violation", Key: "internal/git/fast_ref_test.go:initGitRepo", Reason: "seeds the fast-ref-base fixture with a main branch and one committed file"},
		{Call: "check", Finding: "violation", Key: "internal/git/option_injection_test.go:optionInjectionRepo", Reason: "prepares the repository used to exercise option injection"},
		{Call: "check", Finding: "violation", Key: "internal/git/last_touch_test.go:TestGitManagerLastTouchByPath", Reason: "sets up per-path history"},
		{Call: "check", Finding: "violation", Key: "internal/git/manager_commit_hook_test.go:TestGitManagerCommitIgnoresRepoHooksPath", Reason: "isolates repository hook configuration"},
		{Call: "check", Finding: "violation", Key: "internal/git/manager_commit_hook_test.go:TestGitManagerCommitKeepsUserIdentity", Reason: "isolates user identity configuration"},
		{Call: "check", Finding: "violation", Key: "internal/git/stash_test.go:TestGitManagerPushPullAheadBehind", Reason: "creates a bare remote"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.AnyGo, testDirs...) {
			if declaresLike(f, "moduleroot", "reporoot", "initgitrepo") {
				checkFixtureHelperNames(r, f)
			}
			if !canName(f, "os/exec") {
				continue
			}
			r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a command constructor value names no repository operation"), func(call *ast.CallExpr, id invariants.Identity) {
				first := 0
				if id.Name == "CommandContext" {
					first++
				}
				if initializesRepository(r, f, call, first) {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "runs git init, use internal/testutil/gittest")
				}
			},
				invariants.Identity{Pkg: "os/exec", Name: "Command"},
				invariants.Identity{Pkg: "os/exec", Name: "CommandContext"},
			)
		}
	},
}, {
	// A hold in another parallel test must not hide a missing one here.
	Name:  "hoststate-authority-tests-hold-memos",
	Claim: "Every test entry point accessing host state must release its authority memos during cleanup.",
	Anchors: []invariants.Anchor{
		invariants.Func("test/contract/internal/hoststate", "HoldAuthorityMemos"),
		invariants.Func("test/contract/internal/hoststate", "FreezeTurnAuthority"),
		invariants.Func("test/contract/internal/hoststate", "FreezeWorkerAuthority"),
	},
	Exempt: []invariants.Exemption{{Call: "check", Finding: "violation", Key: "test/contract/internal/hoststate/authority_hold_test.go",
		Reason: "exercises unheld authority accessors to verify ErrAuthorityMemosNotHeld",
	}},
	Check: checkHostStateAuthorityHolds,
}}

func checkFixtureHelperNames(r *invariants.Run, f *invariants.GoFile) {
	f.Funcs(func(fn *ast.FuncDecl) {
		name := strings.ToLower(fn.Name.Name)
		switch {
		case f.IsTest && !strings.HasPrefix(fn.Name.Name, "Test") && strings.Contains(name, "moduleroot"):
			r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "%s; use configlayout.FindModuleRoot", fn.Name.Name)
		case f.IsTest && !strings.HasPrefix(fn.Name.Name, "Test") && strings.Contains(name, "reporoot"):
			r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "%s; use testutil.CheckoutRoot", fn.Name.Name)
		case fn.Name.Name == "initGitRepo":
			r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "initGitRepo; use internal/testutil/gittest")
		}
	})
}

// neverConstant reports an expression that is no constant string whatever the
// types are: it calls a function, or reads a variable of the function around it.
// StringValue would type-check a whole test package to say the same, and the
// program keeps what it learned about that package. string("git") is a conversion.
func neverConstant(f *invariants.GoFile, expr ast.Expr) bool {
	fn := f.EnclosingFunc(expr.Pos())
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			found = found || invariants.TypeName(n.Fun) != "string"
		case *ast.SelectorExpr:
			found = found || neverConstant(f, n.X)
			return false
		case *ast.Ident:
			found = found || fn != nil && declaresVariable(fn, n.Name)
		}
		return !found
	})
	return found
}

// declaresVariable reports whether name is only ever a variable or a parameter
// where fn declares it.
func declaresVariable(fn *ast.FuncDecl, name string) bool {
	variable, constant := false, false
	named := func(id *ast.Ident) bool { return id.Name == name }
	isNamed := func(expr ast.Expr) bool {
		id, ok := expr.(*ast.Ident)
		return ok && named(id)
	}
	names := func(list *ast.FieldList) bool {
		return list != nil && slices.ContainsFunc(list.List, func(field *ast.Field) bool { return slices.ContainsFunc(field.Names, named) })
	}
	variable = names(fn.Recv)
	ast.Inspect(fn, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncType:
			variable = variable || names(n.Params) || names(n.Results)
		case *ast.AssignStmt:
			variable = variable || n.Tok == token.DEFINE && slices.ContainsFunc(n.Lhs, isNamed)
		case *ast.RangeStmt:
			variable = variable || n.Tok == token.DEFINE && (isNamed(n.Key) || isNamed(n.Value))
		case *ast.GenDecl:
			for _, spec := range n.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok && slices.ContainsFunc(value.Names, named) {
					variable = variable || n.Tok == token.VAR
					constant = constant || n.Tok == token.CONST
				}
			}
		}
		return true
	})
	return variable && !constant
}

func initializesRepository(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr, first int) bool {
	name := r.Argument(call, first)
	if neverConstant(f, name) {
		return false
	}
	args := call.Args[first+1:]
	if call.Ellipsis.IsValid() {
		list := ast.Unparen(args[0])
		if id, ok := list.(*ast.Ident); ok {
			list = localSingleAssignments(f.Syntax())[id.Name]
		}
		lit, ok := list.(*ast.CompositeLit)
		if !ok {
			return false
		}
		args = lit.Elts
	}
	// A program held in a name needs its test package type-checked, which only
	// a call that can pass init is worth.
	if !slices.ContainsFunc(args, func(arg ast.Expr) bool {
		value, literal := invariants.LiteralString(arg)
		return !literal && !neverConstant(f, arg) || value == "init"
	}) {
		return false
	}
	dynamic := invariants.AcceptUse("only fixed git init invocations identify fixture construction")
	program, _ := r.StringValue(f, name, dynamic)
	if path.Base(program) != "git" {
		return false
	}
	for _, arg := range args {
		if neverConstant(f, arg) {
			continue
		}
		if value, _ := r.StringValue(f, arg, dynamic); value == "init" {
			return true
		}
	}
	return false
}

const hoststateImportPath = "github.com/lycaon/lycaon/test/contract/internal/hoststate"

// hoststateAccessors are the hoststate functions that reach heldAuthorityMemos,
// which fails unless the test holds the memos.
func hoststateAccessors(r *invariants.Run) []invariants.Identity {
	calls := map[string][]string{}
	for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest }, "test/contract/internal/hoststate") {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Recv != nil || fn.Body == nil {
				return
			}
			invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
				if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
					calls[fn.Name.Name] = append(calls[fn.Name.Name], id.Name)
				}
			})
		})
	}
	reaches := map[string]bool{"heldAuthorityMemos": true}
	var out []invariants.Identity
	for changed := true; changed; {
		changed = false
		for name, callees := range calls {
			if reaches[name] || !slices.ContainsFunc(callees, func(callee string) bool { return reaches[callee] }) {
				continue
			}
			reaches[name], changed = true, true
			if ast.IsExported(name) {
				out = append(out, invariants.Identity{Pkg: hoststateImportPath, Name: name})
			}
		}
	}
	r.Expect(len(out), "hoststate functions that need held memos")
	return out
}

func checkHostStateAuthorityHolds(r *invariants.Run) {
	accessors := hoststateAccessors(r)
	byPkg := map[string][]*invariants.GoFile{}
	for _, f := range r.GoFiles(invariants.Tests, "test/contract") {
		key := f.Dir + "\x00" + f.PkgName
		byPkg[key] = append(byPkg[key], f)
	}
	for _, files := range byPkg {
		importsHostState := false
		for _, f := range files {
			if f.Imports(hoststateImportPath) {
				importsHostState = true
				break
			}
		}
		if !importsHostState {
			continue
		}
		checkHostStateAuthorityHoldPkg(r, files, accessors)
	}
}

func checkHostStateAuthorityHoldPkg(r *invariants.Run, files []*invariants.GoFile, accessors []invariants.Identity) {
	funcPos := map[string]token.Pos{}
	funcRel := map[string]string{}
	unheldDirectAuth := map[string]bool{}
	unheldLocalCalls := map[string][]string{}
	testMainCoversRun := false

	for _, f := range files {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Recv != nil || fn.Body == nil {
				return
			}
			name := fn.Name.Name
			funcPos[name] = fn.Pos()
			funcRel[name] = f.Rel

			isTestMain := name == "TestMain"
			start, end, hasHold := verifiedHoldSpan(r, f, fn, isTestMain)
			if isTestMain && hasHold {
				testMainCoversRun = true
			}

			inspectStmt := func(stmt ast.Stmt) {
				r.RefsTo(f, stmt, func(invariants.Reference) {
					unheldDirectAuth[name] = true
				}, accessors...)
				ast.Inspect(stmt, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name != "" {
						unheldLocalCalls[name] = append(unheldLocalCalls[name], id.Name)
					}
					return true
				})
			}

			for i, stmt := range fn.Body.List {
				if hasHold && i >= start && i < end {
					continue
				}
				inspectStmt(stmt)
			}
		})
	}
	if testMainCoversRun {
		return
	}
	for name, pos := range funcPos {
		if name == "TestMain" || (!strings.HasPrefix(name, "Test") && !strings.HasPrefix(name, "Fuzz") && !strings.HasPrefix(name, "Benchmark")) {
			continue
		}
		visited := map[string]bool{name: true}
		queue := []string{name}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if unheldDirectAuth[cur] {
				if cur == name {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: funcRel[name]}, "%s calls hoststate authority accessor outside a verified HoldAuthorityMemos span", name)
				} else {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: funcRel[name]}, "%s reaches hoststate authority accessor via %s outside a verified HoldAuthorityMemos span", name, cur)
				}
				break
			}
			for _, next := range unheldLocalCalls[cur] {
				if visited[next] {
					continue
				}
				if _, exists := funcPos[next]; exists {
					visited[next] = true
					queue = append(queue, next)
				}
			}
		}
	}
}

// verifiedHoldSpan returns the statement-index range [start, end) in fn.Body.List
// covered by a verified HoldAuthorityMemos acquisition and cleanup pattern.
// Cleanup calls must target the enclosing function's testing.T/F/B/TB parameter,
// an explicit early release stops coverage even if a defer/Cleanup was also
// registered, and in TestMain only an explicit release after the *testing.M
// parameter's direct Run() call is accepted.
func verifiedHoldSpan(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl, isTestMain bool) (int, int, bool) {
	stmts := fn.Body.List
	testParams := testingParamNames(r, f, fn)
	testMainM := ""
	if isTestMain {
		testMainM = testMainMParam(r, f, fn)
	}
	for i, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.ExprStmt:
			if !isTestMain && isCleanupWithHoldCall(r, f, s.X, testParams) {
				return i, len(stmts), true
			}
		case *ast.DeferStmt:
			if !isTestMain && s.Call != nil && isHoldAuthorityCall(r, f, s.Call.Fun) {
				return i, len(stmts), true
			}
		case *ast.AssignStmt:
			if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				continue
			}
			id, ok := ast.Unparen(s.Lhs[0]).(*ast.Ident)
			if !ok || id.Name == "_" || !isHoldAuthorityCall(r, f, s.Rhs[0]) {
				continue
			}
			if end, ok := findVerifiedRelease(stmts, i+1, id.Name, testParams, testMainM); ok {
				return i, end, true
			}
		}
	}
	return 0, 0, false
}

func testingParamNames(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	if fn.Type == nil || fn.Type.Params == nil {
		return out
	}
	for _, field := range fn.Type.Params.List {
		expr := ast.Unparen(field.Type)
		isPtr := false
		if star, ok := expr.(*ast.StarExpr); ok {
			isPtr = true
			expr = ast.Unparen(star.X)
		}
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		validName := (!isPtr && sel.Sel.Name == "TB") || (isPtr && (sel.Sel.Name == "T" || sel.Sel.Name == "F" || sel.Sel.Name == "B"))
		if !validName {
			continue
		}
		id, ok := r.Qualified(f, sel)
		if !ok || id.Pkg != "testing" {
			continue
		}
		for _, name := range field.Names {
			out[name.Name] = true
		}
	}
	return out
}

func testMainMParam(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) string {
	if fn.Type == nil || fn.Type.Params == nil {
		return ""
	}
	for _, field := range fn.Type.Params.List {
		star, ok := ast.Unparen(field.Type).(*ast.StarExpr)
		if !ok {
			continue
		}
		sel, ok := ast.Unparen(star.X).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "M" {
			continue
		}
		id, ok := r.Qualified(f, sel)
		if ok && id.Is("testing", "M") && len(field.Names) > 0 {
			return field.Names[0].Name
		}
	}
	return ""
}

func isHoldAuthorityCall(r *invariants.Run, f *invariants.GoFile, expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 0 || invariants.CalleeName(call) != "HoldAuthorityMemos" {
		return false
	}
	id, ok := r.Qualified(f, call.Fun)
	return ok && id.Is(hoststateImportPath, "HoldAuthorityMemos")
}

func isCleanupCallOn(call *ast.CallExpr, testParams map[string]bool) bool {
	if call == nil || len(call.Args) != 1 {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Cleanup" {
		return false
	}
	recv, ok := ast.Unparen(sel.X).(*ast.Ident)
	return ok && testParams[recv.Name]
}

func isCleanupWithHoldCall(r *invariants.Run, f *invariants.GoFile, expr ast.Expr, testParams map[string]bool) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	return ok && isCleanupCallOn(call, testParams) && isHoldAuthorityCall(r, f, call.Args[0])
}

func findVerifiedRelease(stmts []ast.Stmt, from int, varName string, testParams map[string]bool, testMainM string) (int, bool) {
	isTestMain := testMainM != ""
	sawMRun := false
	hasDeferredCleanup := false
	for j := from; j < len(stmts); j++ {
		if isTestMain && stmtCallsMRun(stmts[j], testMainM) {
			sawMRun = true
		}
		switch s := stmts[j].(type) {
		case *ast.DeferStmt:
			if !isTestMain && isZeroArgIdentCall(s.Call, varName) {
				hasDeferredCleanup = true
			}
		case *ast.ExprStmt:
			call, ok := ast.Unparen(s.X).(*ast.CallExpr)
			if !ok {
				continue
			}
			if !isTestMain && isCleanupCallOn(call, testParams) {
				if arg, ok := ast.Unparen(call.Args[0]).(*ast.Ident); ok && arg.Name == varName {
					hasDeferredCleanup = true
				}
			}
			if isZeroArgIdentCall(call, varName) {
				if isTestMain && !sawMRun {
					return 0, false
				}
				return j, true
			}
		}
	}
	if hasDeferredCleanup {
		return len(stmts), true
	}
	return 0, false
}

func isZeroArgIdentCall(call *ast.CallExpr, name string) bool {
	if call == nil || len(call.Args) != 0 {
		return false
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	return ok && id.Name == name
}

func stmtCallsMRun(stmt ast.Stmt, mParam string) bool {
	if mParam == "" {
		return false
	}
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if _, isClosure := n.(*ast.FuncLit); isClosure {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Run" {
			return true
		}
		if recv, ok := ast.Unparen(sel.X).(*ast.Ident); ok && recv.Name == mParam {
			found = true
			return false
		}
		return true
	})
	return found
}

func directDatabaseScenarios(files ...string) []invariants.Exemption {
	out := make([]invariants.Exemption, 0, len(files))
	for _, file := range files {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: file, Reason: "the scenario opens a store on a crafted file to exercise recovery, backup or search"})
	}
	return out
}

// isEnvelopeOnlyTool selects the envelope-only analysis tool jq,
// which takes path resolution, confinement and caps from safecmd.
func isEnvelopeOnlyTool(f *invariants.GoFile) bool {
	return !f.IsTest && invariants.Under(f, "internal/tools/native/jq")
}

// capNameParts mark a host cap constant safecmd declares.
var capNameParts = []string{"Max", "Timeout", "Bytes", "Depth", "Scan", "Zoom", "Entries", "Paths", "Files", "Matches", "Results", "Pattern", "Context", "Recursive"}

var surveyTools = []invariants.Invariant{{
	Name:  "envelope-only-tools-use-safecmd",
	Claim: "Envelope-only tools use safecmd so they operate within the command envelope.",
	Anchors: append(goPaths([]string{
		"internal/tools/native/jq/decode.go",
	}), invariants.Package("internal/tools/safecmd")),
	Check: func(r *invariants.Run) {
		bannedTargets := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/tools/projectpaths", Name: "ResolveRead"},
			{Pkg: "github.com/lycaon/lycaon/internal/confine", Name: "DefaultConfinement"},
			{Pkg: "github.com/lycaon/lycaon/internal/tools/native/toolkit", Name: "PathEscapeReject"},
		}
		for _, f := range r.GoFiles(isEnvelopeOnlyTool, "internal/tools/native/jq") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s; take it from safecmd", ref.Object)
			}, bannedTargets...)
			for _, decl := range f.Syntax().Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
					continue
				}
				for _, spec := range gen.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						if !isHostCapName(name.Name) {
							continue
						}
						r.ReportAt(name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(name.Pos())}, "redeclares %s; use safecmd", name.Name)
					}
				}
			}
		}
	},
}, {
	Name:    "survey-walks-use-the-shared-primitive",
	Claim:   "Survey surfaces walk project trees only through sandbox.SurveyWalk, the one place the prune policy applies.",
	Anchors: []invariants.Anchor{invariants.Func("internal/sandbox", "SurveyWalk")},
	Check: func(r *invariants.Run) {
		walkDirTargets := []invariants.Identity{
			{Pkg: "path/filepath", Name: "WalkDir"},
			{Pkg: "io/fs", Name: "WalkDir"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/tools/native", "internal/repomap", "internal/workspace", "internal/sandbox") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "raw %s, walk through sandbox.SurveyWalk", ref.Object)
			}, walkDirTargets...)
		}
	},
}}

func isHostCapName(name string) bool {
	if !strings.HasPrefix(name, "host") {
		return false
	}
	for _, part := range capNameParts {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}

func goPaths(rels []string) []invariants.Anchor {
	out := make([]invariants.Anchor, 0, len(rels))
	for _, rel := range rels {
		out = append(out, invariants.GoPath(rel))
	}
	return out
}

var toolIngest = []invariants.Invariant{{
	Name:    "tool-file-ingest-is-size-bounded",
	Claim:   "Tools never read a whole file with os.ReadFile, which puts no limit on its size.",
	Anchors: []invariants.Anchor{invariants.Package("internal/tools")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/tools") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "reads a whole file without a size limit")
			}, invariants.Identity{Pkg: "os", Name: "ReadFile"})
		}
	},
}}

var toolOutcomes = []invariants.Invariant{{
	Name:    "catalog-tools-state-no-uncoded-outcome",
	Claim:   "Catalog tools report refusals through codes; the settled unsuccessful outcome is derived from them, never stated.",
	Anchors: []invariants.Anchor{invariants.Decl("pkg/api", "ToolResultOutcome")},
	Check: func(r *invariants.Run) {
		vocab, ok := invariants.WireVocabularies(r.Corpus).ByName("ToolResultOutcome")
		if !ok {
			r.Fatalf("missing ToolResultOutcome vocabulary")
		}
		failed := vocab.Groups["unsuccessful"]
		r.Expect(len(failed), "unsuccessful tool outcomes")
		api := r.TypedPackage(vocab.GoPackage)
		scope := api.Types.Scope()
		outcome := scope.Lookup(vocab.Name)
		if outcome == nil {
			r.Fatalf("missing type %s", vocab.Name)
		}
		var targets []invariants.Identity
		resolved := map[string]bool{}
		for _, name := range scope.Names() {
			value, ok := scope.Lookup(name).(*types.Const)
			if !ok || !types.Identical(value.Type(), outcome.Type()) || value.Val().Kind() != constant.String {
				continue
			}
			if id := constant.StringVal(value.Val()); failed[id] {
				targets = append(targets, invariants.Identity{Pkg: api.Path, Name: name})
				resolved[id] = true
			}
		}
		for _, id := range slices.Sorted(maps.Keys(failed)) {
			if !resolved[id] {
				r.ReportInput(vocab.Site(id), invariants.ID{Call: "check", Finding: "violation", Key: vocab.Site(id).Key}, "unsuccessful tool outcome %s has no %s constant", id, vocab.Name)
			}
		}
		// Tools publish refusal codes. The host derives the terminal outcome.
		for _, f := range r.GoFiles(invariants.Production, "internal/tools") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "states %s; return a coded refusal", ref.Object.Name)
			}, targets...)
		}
	},
}}
