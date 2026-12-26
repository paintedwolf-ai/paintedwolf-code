package forbiddencalls

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// modelPolicyWrites change device configuration.
var modelPolicyWrites = []string{"PutModelPolicy", "ApplyModelPolicy", "ApplyGlobal", "ApplyProject"}

var hostDoors = []invariants.Invariant{{
	// A commit's paths come from what this session wrote: a shared working
	// tree holds other writers' work, so whole-tree dirtiness is read only
	// where it is narrowed to session authorship.
	Name:    "dirty-tree-reaches-commits-only-through-authorship",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/tools/native/git_commit_staging.go")},
	Exempt:  []invariants.Exemption{{Key: "internal/tools/native/git_commit_staging.go", Reason: "narrows whole-tree dirtiness to session authorship"}},
	Check: func(r *invariants.Run) {
		changedPaths := invariants.Identity{
			Pkg:  "github.com/lycaon/lycaon/internal/git",
			Recv: "GitManager",
			Name: "ChangedPaths",
		}
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/tools/native" }, "internal/tools/native") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if !r.Exempt(f.Rel) {
					r.ReportAt(ref.Pos, "reads ChangedPaths; narrow through session authorship in git_commit_staging.go")
				}
			}, changedPaths)
		}
	},
}, {
	// Boot, wipe and recovery never write model policy: device configuration
	// survives them.
	Name:    "device-config-write-door",
	Anchors: []invariants.Anchor{invariants.Package("internal/app"), invariants.Package("internal/bootrecovery"), invariants.Package("internal/db")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/app", "internal/bootrecovery", "internal/db") {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return
				}
				if contains(modelPolicyWrites, sel.Sel.Name) || isPolicyStoreWrite(sel, sel.Sel.Name) {
					r.ReportAt(call.Pos(), "%s writes device configuration from boot, wipe or recovery", sel.Sel.Name)
				}
			})
		}
	},
}, {
	// Dotted-path reads of workflow variables go through conditions.DotPathGet.
	Name:    "dot-path-reads-have-one-authority",
	Anchors: []invariants.Anchor{invariants.Func("internal/conditions", "DotPathGet")},
	Exempt: []invariants.Exemption{
		{Key: "internal/detectionpack/action_semantics.go:lookupArgPath", Reason: "Sigma rule field lookup over model-authored tool arguments"},
		{Key: "internal/toolschema/path_arguments.go:DeclaredArgument", Reason: "resolves a declared argument path through a JSON Schema's properties and items, not a value map"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if invariants.Under(f, "internal/conditions") {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				if walksDotSeparatedPath(r, f, fn.Body) && !r.Exempt(f.Rel+":"+fn.Name.Name) {
					r.ReportAt(fn.Pos(), "%s walks a dotted path; call conditions.DotPathGet", fn.Name.Name)
				}
			})
		}
	},
}, {
	// HTTP clients carry deadlines and keep a request, with its credentials, at the
	// origin it names: httpclient.Bounded, Streaming or Download.
	Name:    "http-clients-bound-time-and-redirects",
	Anchors: []invariants.Anchor{invariants.Package("internal/httpclient")},
	Exempt: []invariants.Exemption{
		{Key: "internal/pythonruntime/engine_stage.go", Reason: "fetches a public artifact without credentials and verifies its digest"},
		{Key: "internal/session/loopback_holder_describe.go", Reason: "every request, redirected or not, dials one local container socket and carries no credential"},
		{Key: "internal/api/contractfixture/http_interaction_fixtures.go", Reason: "test support that reaches loopback test servers"},
	},
	Check: func(r *invariants.Run) {
		unboundedHTTP := []invariants.Identity{
			{Pkg: "net/http", Name: "DefaultClient"},
			{Pkg: "net/http", Name: "Get"},
			{Pkg: "net/http", Name: "Post"},
			{Pkg: "net/http", Name: "Head"},
			{Pkg: "net/http", Name: "PostForm"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if invariants.Under(f, "internal/httpclient") {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, "http.%s has no deadline; use internal/httpclient", ref.Object.Name)
			}, unboundedHTTP...)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if at := undecidedRedirects(r, f, n); at.IsValid() && !r.Exempt(f.Rel) {
					r.ReportAt(at, "http.Client follows a redirect to any origin; use internal/httpclient or decide it in CheckRedirect")
				}
				return true
			})
		}
	},
}}

// undecidedRedirects reports where a node leaves the redirects of an http.Client
// to net/http: a literal, variable or new value without CheckRedirect, or its removal.
func undecidedRedirects(r *invariants.Run, f *invariants.GoFile, n ast.Node) token.Pos {
	isClient := func(typ ast.Expr) bool {
		if typ == nil || invariants.TypeName(typ) != "Client" {
			return false
		}
		id, ok := r.Qualified(f, typ)
		return ok && id.Is("net/http", "Client")
	}
	switch node := n.(type) {
	case *ast.CompositeLit:
		if !setsField(node, "CheckRedirect") && isClient(node.Type) {
			return node.Pos()
		}
	case *ast.ValueSpec:
		if len(node.Values) == 0 && isClient(node.Type) {
			return node.Pos()
		}
	case *ast.CallExpr:
		if fn, ok := node.Fun.(*ast.Ident); ok && fn.Name == "new" && len(node.Args) == 1 && isClient(node.Args[0]) {
			return node.Pos()
		}
	case *ast.AssignStmt:
		for i, left := range node.Lhs {
			sel, ok := left.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "CheckRedirect" || i >= len(node.Rhs) {
				continue
			}
			if value, ok := node.Rhs[i].(*ast.Ident); ok && value.Name == "nil" {
				return node.Pos()
			}
		}
	}
	return token.NoPos
}

// walksDotSeparatedPath detects a string-keyed dotted-path read: a split on
// "." and an assertion to map[string]any.
func walksDotSeparatedPath(r *invariants.Run, f *invariants.GoFile, body *ast.BlockStmt) bool {
	splitsOnDot, assertsStringMap := false, false
	r.RefsTo(f, body, func(ref invariants.Reference) {
		if ref.Use != invariants.RefCall {
			return
		}
		call := ref.Node.(*ast.CallExpr)
		if len(call.Args) == 2 {
			sep, _ := invariants.StringLit(call.Args[1])
			splitsOnDot = splitsOnDot || sep == "."
		}
	}, invariants.Identity{Pkg: "strings", Name: "Split"})
	ast.Inspect(body, func(n ast.Node) bool {
		if node, ok := n.(*ast.TypeAssertExpr); ok {
			if mp, ok := node.Type.(*ast.MapType); ok {
				if key, ok := mp.Key.(*ast.Ident); ok && key.Name == "string" && isEmptyInterface(mp.Value) {
					assertsStringMap = true
				}
			}
		}
		return true
	})
	return splitsOnDot && assertsStringMap
}

// isEmptyInterface recognizes interface{} and any.
func isEmptyInterface(e ast.Expr) bool {
	switch t := e.(type) {
	case *ast.InterfaceType:
		return t.Methods == nil || len(t.Methods.List) == 0
	case *ast.Ident:
		return t.Name == "any"
	}
	return false
}

func isPolicyStoreWrite(sel *ast.SelectorExpr, name string) bool {
	if name != "PutGlobal" && name != "PutProject" {
		return false
	}
	switch recv := sel.X.(type) {
	case *ast.Ident:
		return recv.Name == "Policy" || recv.Name == "policy"
	case *ast.SelectorExpr:
		return recv.Sel.Name == "Policy"
	default:
		return false
	}
}

// providerEgressChain is each web research step and the guarded call it makes.
var providerEgressChain = [][2]string{
	{"doProviderHTTP", "validateProviderEndpoint"},
	{"doProviderHTTP", "providerHTTPThroughDoor"},
	{"providerHTTPThroughDoor", "ipProviderEgress"},
	{"providerHTTPThroughDoor", "providerHop"},
	{"validateProviderEndpoint", "ipProviderEgress"},
	{"ValidateProviderConfigEndpoint", "resolveProviderEgressIPs"},
}

var egressSeams = []invariants.Invariant{{
	// Web research reaches providers through the guarded transport, which
	// resolves, admits and pins every address.
	Name:    "provider-http-uses-the-egress-guard",
	Anchors: []invariants.Anchor{invariants.Func("internal/egress", "PinnedTransport"), invariants.Package("internal/webresearch")},
	Check: func(r *invariants.Run) {
		const webresearchPkg = "github.com/lycaon/lycaon/internal/webresearch"
		for _, step := range providerEgressChain {
			f, fn := r.FuncNamed("internal/webresearch", step[0])
			calls := false
			r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
				if ref.Use == invariants.RefCall {
					calls = true
				}
			}, invariants.Identity{Pkg: webresearchPkg, Name: step[1]})
			if !calls {
				r.ReportAt(fn.Pos(), "%s must call %s", step[0], step[1])
			}
		}
		httpBypassTargets := []invariants.Identity{
			{Pkg: "net/http", Name: "DefaultClient"},
			{Pkg: "net/http", Name: "ProxyFromEnvironment"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/webresearch") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, "http.%s bypasses the guarded transport", ref.Object.Name)
			}, httpBypassTargets...)
		}
	},
}, {
	// The argv tokenizer and renderer share one whitespace vocabulary,
	// defined in internal/argv/whitespace.go.
	Name:    "argv-has-one-whitespace-vocabulary",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/argv/whitespace.go")},
	Check: func(r *invariants.Run) {
		whitespaceTargets := []invariants.Identity{
			{Pkg: "strings", Name: "TrimSpace"},
			{Pkg: "strings", Name: "TrimLeft"},
			{Pkg: "strings", Name: "TrimRight"},
			{Pkg: "strings", Name: "Fields"},
			{Pkg: "bytes", Name: "TrimSpace"},
			{Pkg: "bytes", Name: "TrimLeft"},
			{Pkg: "bytes", Name: "TrimRight"},
			{Pkg: "bytes", Name: "Fields"},
			{Pkg: "unicode", Name: "IsSpace"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/argv") {
			if f.Rel == "internal/argv/whitespace.go" {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, "calls %s; ask trimCommandLine, trimmedEdge or argSeparator", ref.Object.Name)
			}, whitespaceTargets...)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if v, ok := n.(*ast.BasicLit); ok && v.Kind == token.CHAR && isWhitespaceRune(v.Value) {
					r.ReportAt(v.Pos(), "names the whitespace literal %s; ask argSeparator or trimmedEdge", v.Value)
				}
				return true
			})
		}
	},
}, {
	// A suite that qualifies installed bytes is not an HTTP journey, so a
	// security digest never selects or skips around it.
	Name:    "installed-helper-suite-is-not-a-security-journey",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/test/security")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Tests, "test/security") {
			if strings.Contains(string(f.Bytes()), "installedhelper") {
				r.Report("%s qualifies the installed helper inside the HTTP journey layer", f.Rel)
			}
		}
	},
}}

// isWhitespaceRune recognizes a rune literal for a space character.
func isWhitespaceRune(lit string) bool {
	unquoted, err := strconv.Unquote(lit)
	runes := []rune(unquoted)
	return err == nil && len(runes) == 1 && unicode.IsSpace(runes[0])
}
