package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var security = []invariants.Invariant{{
	// Every protected settings file joined under the overlay directory is a
	// registered basename, so the floor covers it.
	Name:    "settings-overlay-basenames-are-registered",
	Anchors: []invariants.Anchor{invariants.Func("internal/settingsoverlay", "SettingsOverlayBasenames")},
	Check: func(r *invariants.Run) {
		registered := settingsoverlay.SettingsOverlayBasenames()
		r.Expect(len(registered), "registered overlay basenames")
		joinTargets := []invariants.Identity{
			{Pkg: "path/filepath", Name: "Join"},
			{Pkg: "path", Name: "Join"},
		}
		dirs := []string{"internal/settings", "internal/mcp", "internal/llm", "internal/standingpatterns"}
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && contains(dirs, f.Dir) }, dirs...) {
			r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a join function value specifies no settings file"), func(call *ast.CallExpr, _ invariants.Identity) {
				if len(call.Args) < 3 {
					return
				}
				dynamic := invariants.AcceptUse("dynamic paths do not declare a fixed overlay file")
				dir, _ := r.StringValue(f, r.Argument(call, len(call.Args)-2), dynamic)
				base, status := r.StringValue(f, r.Argument(call, len(call.Args)-1), dynamic)
				if dir == settingsoverlay.DirName() && status == invariants.StringConstant && !strings.Contains(base, "/") && !contains(registered, base) {
					r.ReportKey(f.Site(call.Pos()), call.Pos(), "joins %s/%s, which SettingsOverlayBasenames does not register", dir, base)
				}
			}, joinTargets...)
		}
	},
}, {
	// Capability preflight gates on Contract.Supports, never a tool name.
	Name:    "capability-preflight-never-gates-on-a-tool-name",
	Anchors: []invariants.Anchor{invariants.Package("internal/toolcontract")},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(func(f *invariants.GoFile) bool {
			base := path.Base(f.Rel)
			return !f.IsTest && (strings.Contains(base, "capability") || strings.HasPrefix(base, "socket_"))
		}, "internal")
		for _, f := range files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if branch, ok := n.(*ast.IfStmt); ok && branch.Else == nil && rejectsCapabilityBranch(branch.Body) {
					return false
				}
				cmp, ok := n.(*ast.BinaryExpr)
				if !ok || cmp.Op != token.EQL && cmp.Op != token.NEQ {
					return true
				}
				for _, side := range [][2]ast.Expr{{cmp.X, cmp.Y}, {cmp.Y, cmp.X}} {
					id, ok := ast.Unparen(side[0]).(*ast.Ident)
					if !ok {
						continue
					}
					value, status := r.StringValue(f, side[1], invariants.AcceptUse("comparing runtime identifiers does not hardcode a tool"))
					if status != invariants.StringConstant {
						continue
					}
					// A catalog name is a tool even if the parameter was renamed.
					// The tool parameter may also carry an extension tool.
					if id.Name == "tool" || toolcontract.IsCatalog(value) && comparesInput(r, f, id) {
						r.ReportKey(f.Site(cmp.Pos()), cmp.Pos(), "gates capability preflight on the tool name %q", value)
						break
					}
				}
				return true
			})
		}
	},
}, {
	// Equivalence classes document a pack; the matcher, selection and rule
	// code never read them, so they cannot widen a match.
	Name: "detection-pack-matcher-ignores-equivalents",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/detectionpack", "Pack.Equivalents"),
		invariants.GoPath("internal/detectionpack/matcher.go"),
		invariants.GoPath("internal/detectionpack/selection.go"),
		invariants.GoPath("internal/detectionpack/rule.go"),
	},
	Check: func(r *invariants.Run) {
		for _, rel := range []string{"internal/detectionpack/matcher.go", "internal/detectionpack/selection.go", "internal/detectionpack/rule.go"} {
			f := r.GoFile(rel)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == "Equivalents" {
					r.ReportAt(id.Pos(), "reads Equivalents")
				}
				return true
			})
		}
	},
}, {
	// Command matching belongs to detection packs and the human rule matcher;
	// settings code adds no new command or argv pattern matching.
	Name:    "settings-adds-no-command-matchers",
	Anchors: []invariants.Anchor{invariants.Func("internal/settings", "MatchCommandPattern")},
	Check: func(r *invariants.Run) {
		matcherTargets := []invariants.Identity{
			{Pkg: "strings", Name: "Contains"},
			{Pkg: "strings", Name: "HasPrefix"},
			{Pkg: "strings", Name: "ContainsAny"},
			{Pkg: "strings", Name: "HasSuffix"},
			{Pkg: "regexp", Name: "MatchString"},
			{Pkg: "regexp", Name: "Match"},
			{Pkg: "regexp", Name: "Compile"},
			{Pkg: "regexp", Name: "MustCompile"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/settings") {
			f.Funcs(func(fn *ast.FuncDecl) {
				r.CallsTo(f, fn.Body, invariants.AcceptUse("a matcher alone receives no command"), func(call *ast.CallExpr, target invariants.Identity) {
					if len(call.Args) > 0 && argLooksLikeCommandOrArgv(call.Args[0]) {
						r.ReportKey(f.Site(call.Pos()), call.Pos(), "%s matches %s.%s on a command or argv", fn.Name.Name, target.Pkg, target.Name)
					}
				}, matcherTargets...)
			})
		}
	},
}}

// A local discriminator can share a spelling with a tool. For instance,
// a path permission read from approval details can be "read". Follow
// renamed input parameters, including direct assignments to locals.
func comparesInput(r *invariants.Run, f *invariants.GoFile, id *ast.Ident) bool {
	fn := f.EnclosingFunc(id.Pos())
	pkg := r.Types().Packages[f.Pkg]
	if fn == nil || pkg == nil {
		return false
	}
	input := map[types.Object]bool{}
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			input[pkg.Info.ObjectOf(name)] = true
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Pos() >= id.Pos() || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, lhs := range assign.Lhs {
			left, ok := lhs.(*ast.Ident)
			right, direct := ast.Unparen(assign.Rhs[i]).(*ast.Ident)
			if ok && direct && input[pkg.Info.ObjectOf(right)] {
				input[pkg.Info.ObjectOf(left)] = true
			}
		}
		return true
	})
	return input[pkg.Info.ObjectOf(id)]
}

func rejectsCapabilityBranch(body *ast.BlockStmt) bool {
	if len(body.List) != 1 {
		return false
	}
	ret, ok := body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	call, ok := ret.Results[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 5 {
		return false
	}
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "rejectBeforeInvoke" {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	if !ok || receiver.Name != "e" {
		return false
	}
	rejection, ok := call.Args[4].(*ast.UnaryExpr)
	if !ok || rejection.Op != token.AND {
		return false
	}
	literal, ok := rejection.X.(*ast.CompositeLit)
	if !ok {
		return false
	}
	kind, ok := literal.Type.(*ast.Ident)
	return ok && kind.Name == "ToolReject"
}

func argLooksLikeCommandOrArgv(expr ast.Expr) bool {
	switch x := expr.(type) {
	case *ast.Ident:
		switch x.Name {
		case "command", "cmd", "normalized", "argv", "token", "tok", "arg", "args":
			return true
		}
	case *ast.SelectorExpr:
		if x.Sel != nil {
			switch x.Sel.Name {
			case "Command", "Argv", "Args":
				return true
			}
		}
	case *ast.CallExpr:
		// strings.Fields(command), strings.TrimSpace(command), etc.
		if len(x.Args) > 0 {
			return argLooksLikeCommandOrArgv(x.Args[0])
		}
	}
	return false
}

var approvalMint = []invariants.Invariant{{
	// A tool_approval checkpoint is minted on reviewed seams only, so one
	// gate decides every interruption.
	Name:    "approvals-have-one-mint-seam",
	Anchors: []invariants.Anchor{invariants.Decl("internal/hitl", "CheckpointRequest"), invariants.Decl("pkg/api", "CheckpointKindToolApproval")},
	Exempt: []invariants.Exemption{
		{Key: "internal/toolexecution/executor_tool_approval.go", Reason: "the executor's raise-and-wait seam"},
		{Key: "internal/session/sandbox_ask_broker.go", Reason: "the sandbox capability ask lifecycle the brokers share"},
		{Key: "internal/api/harness_approval.go", Reason: "the harness control plane raises a card for driven test stacks"},
	},
	Check: func(r *invariants.Run) {
		const hitlPkg = "github.com/lycaon/lycaon/internal/hitl"
		toolApprovalKind := invariants.Identity{Pkg: "github.com/lycaon/lycaon/pkg/api", Name: "CheckpointKindToolApproval"}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if !f.Imports(hitlPkg) {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || invariants.TypeName(lit.Type) != "CheckpointRequest" {
					return true
				}
				if id, ok := r.Qualified(f, lit.Type); !ok || !id.Is(hitlPkg, "CheckpointRequest") {
					return true
				}
				toolApproval := false
				r.RefsTo(f, lit, func(invariants.Reference) {
					toolApproval = true
				}, toolApprovalKind)
				if toolApproval && !r.Exempt(f.Rel) {
					r.ReportAt(lit.Pos(), "mints a tool_approval checkpoint outside the raise seams")
				}
				return true
			})
		}
	},
}}

// packageManagerWords name package-manager environment or layouts; word
// boundaries keep identifiers such as "component" out.
var packageManagerWords = regexp.MustCompile(`(?i)(NPM_CONFIG|\bnpm\b|\bpnpm\b|\byarn\b|\bnpmrc\b|node_modules|\bcargo\b)`)

var runnerNeutrality = []invariants.Invariant{{
	// The command runner treats every program alike: no package-manager
	// environment or classifier, in code or in comments that would guide one.
	Name:    "exec-command-runner-has-no-package-manager-special-cases",
	Anchors: []invariants.Anchor{invariants.Package("internal/exec"), invariants.Package("internal/hostcmd")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/exec", "internal/hostcmd") {
			for i, line := range strings.Split(string(f.Bytes()), "\n") {
				if packageManagerWords.MatchString(line) {
					r.Report("%s:%d names a package manager: %s", f.Rel, i+1, strings.TrimSpace(line))
				}
			}
		}
	},
}, {
	// Sensitive-path classification resolves symlinks first, through
	// (*sensitivepath.Catalog).ClassifyResolved.
	Name:    "sensitive-path-classification-has-one-source",
	Anchors: []invariants.Anchor{invariants.Func("internal/sensitivepath", "Catalog.ClassifyResolved")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Match" && sel.Sel.Name != "MatchCovering" {
					return
				}
				if recv, ok := sel.X.(*ast.SelectorExpr); ok && recv.Sel.Name == "Locations" && !invariants.Under(f, "internal/sensitivepath") {
					r.ReportAt(call.Pos(), "Catalog.%s bypasses symlink resolution; use ClassifyResolved", sel.Sel.Name)
				}
			})
		}
	},
}}

// trustChainHelperFlags are the helper flags the confined launch pipeline
// passes; the profile travels over the inherited descriptor.
var trustChainHelperFlags = []string{"__confine-exec", "--profile-fd", "--"}

var trustChain = []invariants.Invariant{{
	// The confined launch pipeline has three inputs. A profile read from the
	// environment, a staged file or an unknown flag would be a fourth.
	Name:    "trust-chain-has-closed-inputs",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "CommandWithLaunchMark"), invariants.Func("internal/confine", "runHelper")},
	Check: func(r *invariants.Run) {
		osTargets := []invariants.Identity{
			{Pkg: "os", Name: "Getenv"},
			{Pkg: "os", Name: "LookupEnv"},
			{Pkg: "os", Name: "Open"},
			{Pkg: "os", Name: "OpenFile"},
			{Pkg: "os", Name: "ReadFile"},
			{Pkg: "os", Name: "Readlink"},
		}
		for _, name := range []string{"CommandWithLaunchMark", "runHelper"} {
			fn := r.FuncDecl("internal/confine", name)
			f := r.Declaration("internal/confine", name).File
			r.CallsTo(f, fn.Body, invariants.ReportUse("environment or file reader used as a value, its arguments cannot be checked"), func(call *ast.CallExpr, target invariants.Identity) {
				switch target.Name {
				case "Getenv", "LookupEnv":
					if literalArgMatches(call, mentionsProfile) {
						r.ReportKey(f.Site(call.Pos()), call.Pos(), "%s reads a profile from the environment", name)
					}
				case "Open", "OpenFile", "ReadFile", "Readlink":
					if literalArgMatches(call, mentionsProfile) || literalArgMatches(call, isStagingPath) {
						r.ReportKey(f.Site(call.Pos()), call.Pos(), "%s reads a profile from a file; pass it over the pipe", name)
					}
				}
			}, osTargets...)
			invariants.StringLits(fn.Body, func(lit *ast.BasicLit, value string) {
				if strings.HasPrefix(value, "--") && !contains(trustChainHelperFlags, value) &&
					(strings.Contains(value, "profile") || strings.Contains(value, "sandbox")) {
					r.ReportAt(lit.Pos(), "%s passes the unknown helper flag %s", name, value)
				}
				if isStagingPath(value) {
					r.ReportAt(lit.Pos(), "%s names a profile staging path", name)
				}
			})
		}
	},
}}

func literalArgMatches(call *ast.CallExpr, match func(string) bool) bool {
	for _, arg := range call.Args {
		if value, ok := invariants.StringLit(arg); ok && match(value) {
			return true
		}
	}
	return false
}

func mentionsProfile(value string) bool {
	lower := strings.ToLower(value)
	return strings.Contains(lower, "profile") || strings.Contains(lower, "sandbox") || strings.Contains(lower, "sbpl")
}

func isStagingPath(value string) bool {
	return strings.HasSuffix(value, ".sb") || strings.Contains(value, "lycaon-sbpl-")
}
