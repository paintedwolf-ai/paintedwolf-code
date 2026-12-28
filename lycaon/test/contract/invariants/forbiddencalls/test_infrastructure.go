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

var testInfrastructure = []invariants.Invariant{{
	Name:    "refusal-witnesses-use-source-identity",
	Claim:   "Refusal witnesses use source identity.",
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
						r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(sel.Pos())}, "refusal fixture selects a source line; use its function and emission")
					}
				}
				return true
			})
		}
	},
}, {
	// Leak teardown and its ignore list are shared through one seam.
	Name:    "goleak-through-testutil",
	Claim:   "Leak teardown and its ignore list are shared through one seam.",
	Anchors: []invariants.Anchor{invariants.Func("internal/testutil/resourceguard", "VerifyNoLeaks")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.AnyGo, testDirs...) {
			if f.Rel == "internal/testutil/resourceguard/leakcheck.go" {
				continue
			}
			r.PackageRefs(f, f.Syntax(), "go.uber.org/goleak", func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "goleak.%s outside resourceguard.VerifyNoLeaks", ref.Object.Name)
			})
		}
	},
}, {
	// Process-wide test setup lives in internal/testsetup.
	Name:    "test-main-uses-shared-setup",
	Claim:   "Process-wide test setup lives in internal/testsetup.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/testsetup")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Name.Name != "TestMain" {
					return
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						switch sel.Sel.Name {
						case "LoadRegistryFromConfigRoot", "SetGuidanceRenderer", "TestingEnableBundledBinary":
							r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(sel.Pos())}, "TestMain repeats %s; route it through internal/testsetup", sel.Sel.Name)
						}
					}
					return true
				})
			})
		}
	},
}, {
	// A test binary that runs the pinned Git enables it, or its fixtures
	// resolve whatever Git the host has.
	Name:    "git-fixtures-enable-the-pinned-binary",
	Claim:   "A test binary that runs the pinned Git enables it, or its fixtures resolve whatever Git the host has.",
	Anchors: []invariants.Anchor{invariants.Func("internal/testsetup/git", "Enable"), invariants.Package("internal/testutil/gittest")},
	Check: func(r *invariants.Run) {
		const gittest = "github.com/lycaon/lycaon/internal/testutil/gittest"
		gitEnable := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/testsetup/git", Name: "Enable"}
		uses, enables := map[string]string{}, map[string]bool{}
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			r.PackageRefs(f, f.Syntax(), gittest, func(invariants.Reference) {
				if uses[f.Dir] == "" {
					uses[f.Dir] = f.Rel
				}
			})
			r.RefsTo(f, f.Syntax(), func(invariants.Reference) {
				enables[f.Dir] = true
			}, gitEnable)
		}
		for dir, file := range uses {
			if !enables[dir] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s uses Git fixtures without gittestsetup.Enable in the package TestMain", file)
			}
		}
	},
}, {
	// Disposable test databases come from testdbfixture.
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
		"internal/db/search_global_scope_test.go",
		"internal/db/search_projection_test.go",
		"internal/db/search_sync_probe_test.go",
		"internal/project/promotion_engine_test.go",
	),
	Check: func(r *invariants.Run) {
		dbOpen := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/db", Name: "Open"}
		for _, f := range r.GoFiles(invariants.Tests, testDirs...) {
			if f.Dir == "internal/db" && f.PkgName == "db" {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use == invariants.RefCall && len(ref.Node.(*ast.CallExpr).Args) == 0 {
					return
				}
				if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "direct db.Open; use testdbfixture")
				}
			}, dbOpen)
		}
	},
}, {
	// Module roots, checkout roots and repository setup have one helper each.
	Name:  "repository-fixtures-stay-centralized",
	Claim: "Module roots, checkout roots and repository setup have one helper each.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/configlayout", "FindModuleRoot"),
		invariants.Func("internal/testutil", "CheckoutRoot"),
		invariants.Package("internal/testutil/gittest"),
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.AnyGo, testDirs...) {
			f.Funcs(func(fn *ast.FuncDecl) {
				name := strings.ToLower(fn.Name.Name)
				switch {
				case f.IsTest && !strings.HasPrefix(fn.Name.Name, "Test") && strings.Contains(name, "moduleroot"):
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "%s; use configlayout.FindModuleRoot", fn.Name.Name)
				case f.IsTest && !strings.HasPrefix(fn.Name.Name, "Test") && strings.Contains(name, "reporoot"):
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "%s; use testutil.CheckoutRoot", fn.Name.Name)
				case fn.Name.Name == "initGitRepo" && !invariants.Under(f, "internal/git"):
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(fn.Pos())}, "initGitRepo; use internal/testutil/gittest")
				}
			})
			if invariants.Under(f, "internal/git", "internal/testutil/gittest") {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					return
				}
				call := ref.Node.(*ast.CallExpr)
				hasGit, hasInit := false, false
				for _, arg := range call.Args {
					value, _ := invariants.LiteralString(arg)
					hasGit = hasGit || value == "git"
					hasInit = hasInit || value == "init"
				}
				if hasGit && hasInit {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "runs git init; use internal/testutil/gittest")
				}
			},
				invariants.Identity{Pkg: "os/exec", Name: "Command"},
				invariants.Identity{Pkg: "os/exec", Name: "CommandContext"},
			)
		}
	},
}, {
	// Every test or fuzz entry point reaching a hoststate authority accessor
	// must open and release HoldAuthorityMemos with a verified cleanup pattern
	// (t.Cleanup/defer in tests or helpers, or explicit release after m.Run in
	// TestMain) covering the accessor statement, so an ambient hold from
	// another parallel test cannot mask a missing hold at the call site.
	Name:  "hoststate-authority-tests-hold-memos",
	Claim: "Every test or fuzz entry point reaching a hoststate authority accessor must open and release HoldAuthorityMemos with a verified cleanup pattern (t.Cleanup/defer in tests or helpers, or explicit release after m.Run in TestMain) covering the accessor statement, so an ambient hold from another parallel test cannot mask a missing hold at the call site.",
	Anchors: []invariants.Anchor{
		invariants.Func("test/contract/internal/hoststate", "HoldAuthorityMemos"),
		invariants.Func("test/contract/internal/hoststate", "FreezeTurnAuthority"),
		invariants.Func("test/contract/internal/hoststate", "FreezeWorkerAuthority"),
	},
	Exempt: []invariants.Exemption{{
		Call: "check", Finding: "violation", Key: "test/contract/internal/hoststate/authority_hold_test.go",
		Reason: "exercises unheld authority accessors to verify ErrAuthorityMemosNotHeld",
	}},
	Check: checkHostStateAuthorityHolds,
}}

const hoststateImportPath = "github.com/lycaon/lycaon/test/contract/internal/hoststate"

var hoststateAuthorityAccessors = map[string]bool{
	"BuildWorkerState":                 true,
	"ExecutorForOverlay":               true,
	"FreezeTurnAuthority":              true,
	"FreezeTurnAuthorityWithResources": true,
	"FreezeWorkerAuthority":            true,
	"RegistryAndExecutorForOverlay":    true,
	"ResolveWorkerSeed":                true,
	"WorkerReaderForSession":           true,
	"WorkerStates":                     true,
}

var hoststateAccessorTargets = func() []invariants.Identity {
	out := make([]invariants.Identity, 0, len(hoststateAuthorityAccessors))
	for name := range hoststateAuthorityAccessors {
		out = append(out, invariants.Identity{Pkg: hoststateImportPath, Name: name})
	}
	return out
}()

func checkHostStateAuthorityHolds(r *invariants.Run) {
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
		checkHostStateAuthorityHoldPkg(r, files)
	}
}

func checkHostStateAuthorityHoldPkg(r *invariants.Run, files []*invariants.GoFile) {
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
				}, hoststateAccessorTargets...)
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
		if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: funcRel[name]}) {
			continue
		}
		visited := map[string]bool{name: true}
		queue := []string{name}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if unheldDirectAuth[cur] {
				if cur == name {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s calls hoststate authority accessor outside a verified HoldAuthorityMemos span", name)
				} else {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s reaches hoststate authority accessor via %s outside a verified HoldAuthorityMemos span", name, cur)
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

// isEnvelopeOnlyTool selects the envelope-only analysis tools, find, grep
// and jq, which take path resolution, confinement and caps from safecmd.
func isEnvelopeOnlyTool(f *invariants.GoFile) bool {
	base := path.Base(f.Rel)
	return !f.IsTest && (invariants.Under(f, "internal/tools/native/jq") ||
		f.Dir == "internal/tools/native/survey" && (strings.HasPrefix(base, "find") || strings.HasPrefix(base, "grep")))
}

// capNameParts mark a host cap constant safecmd declares.
var capNameParts = []string{"Max", "Timeout", "Bytes", "Depth", "Scan", "Zoom", "Entries", "Paths", "Files", "Matches", "Results", "Pattern", "Context", "Recursive"}

var surveyTools = []invariants.Invariant{{
	Name:  "envelope-only-tools-use-safecmd",
	Claim: "Envelope only tools use safecmd.",
	Anchors: append(goPaths([]string{
		"internal/tools/native/survey/find.go",
		"internal/tools/native/survey/find_walk.go",
		"internal/tools/native/survey/grep.go",
		"internal/tools/native/jq/decode.go",
	}), invariants.Package("internal/tools/safecmd")),
	Check: func(r *invariants.Run) {
		bannedTargets := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/tools/projectpaths", Name: "ResolveRead"},
			{Pkg: "github.com/lycaon/lycaon/internal/confine", Name: "DefaultConfinement"},
			{Pkg: "github.com/lycaon/lycaon/internal/tools/native/toolkit", Name: "PathEscapeReject"},
		}
		for _, f := range r.GoFiles(isEnvelopeOnlyTool, "internal/tools/native/survey", "internal/tools/native/jq") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "%s; take it from safecmd", ref.Object)
			}, bannedTargets...)
			for _, decl := range f.Syntax().Decls {
				gen, ok := decl.(*ast.GenDecl)
				if !ok || (gen.Tok != token.CONST && gen.Tok != token.VAR) {
					continue
				}
				for _, spec := range gen.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						if !isHostCapName(name.Name) || (gen.Tok == token.VAR && r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + name.Name})) {
							continue
						}
						r.ReportAt(name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(name.Pos())}, "redeclares %s; use safecmd", name.Name)
					}
				}
			}
		}
	},
}, {
	// Survey surfaces walk project trees only through sandbox.SurveyWalk,
	// the one place the prune policy applies.
	Name:    "survey-walks-use-the-shared-primitive",
	Claim:   "Survey surfaces walk project trees only through sandbox.SurveyWalk, the one place the prune policy applies.",
	Anchors: []invariants.Anchor{invariants.Func("internal/sandbox", "SurveyWalk")},
	Check: func(r *invariants.Run) {
		walkDirTargets := []invariants.Identity{
			{Pkg: "path/filepath", Name: "WalkDir"},
			{Pkg: "io/fs", Name: "WalkDir"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/tools/native", "internal/repomap", "internal/workspace", "internal/sandbox") {
			if f.Rel == "internal/sandbox/survey_walk.go" {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "raw %s; walk through sandbox.SurveyWalk", ref.Object)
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
	// A tool reads a whole file only after bounding it: a stat of its size
	// or a spill to disk in the same function.
	Name:    "tool-file-ingest-is-size-bounded",
	Claim:   "A tool reads a whole file only after bounding it: a stat of its size or a spill to disk in the same function.",
	Anchors: []invariants.Anchor{invariants.Package("internal/tools")},
	Check: func(r *invariants.Run) {
		readFile := invariants.Identity{Pkg: "os", Name: "ReadFile"}
		for _, f := range r.GoFiles(invariants.Production, "internal/tools") {
			f.Funcs(func(fn *ast.FuncDecl) {
				var slurps []token.Pos
				bounded := false
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					slurps = append(slurps, ref.Pos)
				}, readFile)
				invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
					if callee := invariants.CalleeName(call); callee == "Size" || strings.HasSuffix(callee, "SpillBytes") {
						bounded = true
					}
				})
				for _, pos := range slurps {
					if !bounded {
						r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s reads a whole file without bounding its size", fn.Name.Name)
					}
				}
			})
		}
	},
}}

var toolOutcomes = []invariants.Invariant{{
	Name:    "catalog-tools-state-no-uncoded-outcome",
	Claim:   "Catalog tools state no uncoded outcome.",
	Anchors: []invariants.Anchor{invariants.Decl("pkg/api", "ToolResultOutcome")},
	Check: func(r *invariants.Run) {
		vocab, ok := invariants.Vocabularies(r.Corpus).ByName("ToolResultOutcome")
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
		var resolved []invariants.Item
		for _, name := range scope.Names() {
			value, ok := scope.Lookup(name).(*types.Const)
			if !ok || !types.Identical(value.Type(), outcome.Type()) || value.Val().Kind() != constant.String {
				continue
			}
			if id := constant.StringVal(value.Val()); failed[id] {
				targets = append(targets, invariants.Identity{Pkg: api.Path, Name: name})
				resolved = append(resolved, invariants.GoItem(id, value.Pos()))
			}
		}
		var failedItems []invariants.Item
		for _, k := range slices.Collect(maps.Keys(failed)) {
			failedItems = append(failedItems, invariants.InputItem(invariants.InputSite{File: "docs/openapi/vocab/ToolResultOutcome.yaml", Key: k}))
		}
		r.ExactCoverage("unsuccessful_tool_outcomes",
			invariants.Side{Name: "declared unsuccessful tool outcomes", Items: failedItems},
			invariants.Side{Name: "resolved Go ToolResultOutcome constants", Items: resolved},
		)
		// Tools publish refusal codes. The host derives the terminal outcome.
		for _, f := range r.GoFiles(invariants.Production, "internal/tools") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "states %s; return a coded refusal", ref.Object.Name)
			}, targets...)
		}
	},
}}
