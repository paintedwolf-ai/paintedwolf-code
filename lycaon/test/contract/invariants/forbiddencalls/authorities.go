package forbiddencalls

import (
	"go/ast"
	"go/token"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolchain"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

var authorities = []invariants.Invariant{{
	// Loopback decided from a host string has one authority, internal/egress.
	// Deciding it from a resolved netip.Addr is the floor and needs none.
	Name:    "loopback-from-a-name-has-one-authority",
	Anchors: []invariants.Anchor{invariants.Func("internal/egress", "SyntacticLoopback"), invariants.Func("internal/egress", "LoopbackLiteral")},
	Exempt: []invariants.Exemption{
		{Key: "internal/hostproxy/policy.go", Reason: "proxy bypass also treats the RFC 6761 *.localhost names as local, which suits skipping a proxy and not deciding what to bind"},
		{Key: "internal/projectstack/doclinks.go", Reason: "asks whether a documentation URL is public, covering private, unspecified and link-local ranges too"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/egress") || !fileDecidesLoopbackFromAString(f.Syntax()) || r.Exempt(f.Rel) {
				continue
			}
			r.Report("%s decides loopback from a host string: use egress.SyntacticLoopback for a name, egress.LoopbackLiteral for an address literal", f.Rel)
		}
	},
}, {
	// A file that consults a classification authority resolves paths through
	// fspath.CanonicalPath: EvalSymlinks cannot see the /System/Volumes/Data
	// firmlink or a case-insensitive volume, so one location keeps two names.
	Name:    "path-identity-has-one-authority",
	Anchors: []invariants.Anchor{invariants.Func("internal/fspath", "CanonicalPath")},
	Exempt: []invariants.Exemption{
		{Key: "internal/projectsource/source_lifecycle.go", Reason: "lifecycle writes reject dangling parent links and retain the selected directory entry"},
		{Key: "internal/fseffect/transaction_windows.go", Reason: "atomic replace refuses symlink components rather than following them"},
	},
	Check: func(r *invariants.Run) {
		classifiers := []string{
			"github.com/lycaon/lycaon/internal/sensitivepath",
			"github.com/lycaon/lycaon/internal/settingsoverlay",
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/fspath") || !callsFilepath(r, f, f.Syntax(), "EvalSymlinks") || r.Exempt(f.Rel) {
				continue
			}
			for _, p := range classifiers {
				if f.Imports(p) {
					r.Report("%s consults %s and resolves paths itself; use fspath.CanonicalPath", f.Rel, p)
					break
				}
			}
			if resolvesByClimbing(r, f) {
				r.Report("%s resolves a missing path tail by climbing parents; use fspath.CanonicalPath", f.Rel)
			}
		}
	},
}}

// callsFilepath reports a path/filepath.name reference below node.
func callsFilepath(r *invariants.Run, f *invariants.GoFile, node ast.Node, name string) bool {
	found := false
	r.RefsTo(f, node, func(invariants.Reference) {
		found = true
	}, invariants.Identity{Pkg: "path/filepath", Name: name})
	return found
}

// resolvesByClimbing finds a loop that both resolves symlinks and takes
// filepath.Dir.
func resolvesByClimbing(r *invariants.Run, f *invariants.GoFile) bool {
	found := false
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		var body ast.Node
		switch loop := n.(type) {
		case *ast.ForStmt:
			body = loop.Body
		case *ast.RangeStmt:
			body = loop.Body
		default:
			return !found
		}
		found = found || callsFilepath(r, f, body, "EvalSymlinks") && callsFilepath(r, f, body, "Dir")
		return !found
	})
	return found
}

// fileDecidesLoopbackFromAString finds predicates that infer loopback from a name.
// Predicates over resolved addresses are outside this rule.
func fileDecidesLoopbackFromAString(f *ast.File) bool {
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if found {
			return false
		}
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !takesAName(fn) || !returnsBool(fn) {
			return true
		}
		if bodyDecidesLoopback(fn.Body) {
			found = true
			return false
		}
		return true
	})
	return found
}

// takesAName reports a parameter that is a spelling rather than a resolved
// address: a bare string, or a URL, which is a string with structure.
func takesAName(fn *ast.FuncDecl) bool {
	if fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		switch t := field.Type.(type) {
		case *ast.Ident:
			if t.Name == "string" {
				return true
			}
		case *ast.StarExpr:
			if sel, ok := t.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "URL" {
				return true
			}
		}
	}
	return false
}

func returnsBool(fn *ast.FuncDecl) bool {
	if fn.Type.Results == nil {
		return false
	}
	for _, field := range fn.Type.Results.List {
		if id, ok := field.Type.(*ast.Ident); ok && id.Name == "bool" {
			return true
		}
	}
	return false
}

// bodyDecidesLoopback looks for the reserved name used in a comparison, or a
// parse-then-IsLoopback pair. A bare mention of the word is not enough.
func bodyDecidesLoopback(body *ast.BlockStmt) bool {
	comparesName, parses, checksLoopback := false, false, false
	isLocalhost := func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		return ok && strings.EqualFold(strings.Trim(lit.Value, `\"`), "localhost")
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op.String() == "==" && (isLocalhost(node.X) || isLocalhost(node.Y)) {
				comparesName = true
			}
		case *ast.CaseClause:
			for _, expr := range node.List {
				if isLocalhost(expr) {
					comparesName = true
				}
			}
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "ParseIP", "ParseAddr":
					parses = true
				case "IsLoopback":
					checksLoopback = true
				case "EqualFold":
					for _, arg := range node.Args {
						if isLocalhost(arg) {
							comparesName = true
						}
					}
				}
			}
		}
		return true
	})
	return comparesName || (parses && checksLoopback)
}

// confinementProducers name every file that builds a confinement, with the
// provenance of its roots.
var confinementProducers = []invariants.Exemption{
	{Key: "internal/tools/native/command/command_exec.go", Reason: "commandConfineRoots(tctx, extraWriteRoots): host-selected root, attached roots and the approved chat write-root overlay"},
	{Key: "internal/tools/native/terminal/session_open.go", Reason: "tools.ConfineRootsForAction(tctx): host provenance only"},
	{Key: "internal/mcp/connector.go", Reason: "stdioConfinement(roots): server spawn roots from the session, never from tool arguments"},
	{Key: "internal/scan/bundled_confinement.go", Reason: "bundled OpenGrep: project read-only plus the exact host output root, network denied, mandatory application"},
	{Key: "internal/confine/confine.go", Reason: "DefaultConfinement and the profile builders themselves"},
	{Key: "internal/confine/write_rules.go", Reason: "FileRule: asks the rule layers which rule names a path; it starts nothing"},
	{Key: "internal/documentcore/process.go", Reason: "native document core: only its own scratch root, network denied, mandatory application"},
	{Key: "internal/visualscreen/ocr_tesseract.go", Reason: "bundled OCR engine: only its own per-image scratch root, network denied, mandatory application"},
	{Key: "internal/layeredfs/adapter/viewconfine/viewconfine.go", Reason: "workerBox(view roots): a worker's shape, to prove denial; host-derived roots only, network denied"},
	{Key: "internal/testsetup/confine/refusals.go", Reason: "test fixture probe verifying sandbox refusal stream readiness in a temporary directory"},
	{Key: "internal/exec/prepared.go", Reason: "Confinement{HostExecution: true}: no roots; the explicit host disposition when a launch plan carries no agent boundary"},
}

var confinement = []invariants.Invariant{{
	// Execution boundaries consult one refusal predicate, and durable roots
	// never come from a string literal.
	Name:    "write-root-producers-share-one-predicate",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "AttachedWriteRootRefused"), invariants.Decl("internal/confine", "Confinement.Roots")},
	Check: func(r *invariants.Run) {
		consulted := false
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.FuncDecl:
					if node.Name.Name == "AttachedWriteRootRefused" && node.Recv == nil && invariants.Under(f, "internal/confine") {
						return false
					}
				case *ast.Ident:
					consulted = consulted || node.Name == "AttachedWriteRootRefused" && invariants.Under(f, "internal/confine")
				case *ast.CompositeLit:
					if !invariants.Under(f, "internal/confine") && invariants.TypeName(node.Type) == "Confinement" && literalRoots(node) {
						r.ReportAt(node.Pos(), "Confinement.Roots built from a string literal; roots come through AttachedWriteRootRefused gates")
					}
				}
				return true
			})
		}
		if !consulted {
			r.Report("internal/confine never consults AttachedWriteRootRefused")
		}
	},
}, {
	// Every file that builds a confinement is reviewed with its roots'
	// provenance; new producers route roots through tools.ConfineRootsForAction.
	Name:    "confinement-producers-are-inventoried",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "DefaultConfinement"), invariants.Func("internal/tools", "ConfineRootsForAction")},
	Exempt:  confinementProducers,
	Check: func(r *invariants.Run) {
		confinementTargets := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/confine", Name: "DefaultConfinement"},
			{Pkg: "github.com/lycaon/lycaon/internal/mcp", Name: "stdioConfinement"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			produces := false
			r.RefsTo(f, f.Syntax(), func(invariants.Reference) {
				produces = true
			}, confinementTargets...)
			if !produces {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					if lit, ok := n.(*ast.CompositeLit); ok && invariants.TypeName(lit.Type) == "Confinement" {
						produces = true
					}
					return !produces
				})
			}
			if produces && !r.Exempt(f.Rel) {
				r.Report("%s builds a confinement outside the reviewed producers", f.Rel)
			}
		}
	},
}, {
	// A program started with an attached folder in reach is told the project's
	// write rules, or its site records why it reaches none.
	Name: "launch-boundaries-carry-the-write-rules",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/confine", "Request.WriteRules"),
		invariants.Decl("internal/confine", "Confinement.WriteRules"),
		invariants.Decl("internal/hitl", "ActionConfineInputs.WriteRules"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/browser/session_boundary.go", Reason: "the managed cache and the profile; the host saves downloads itself"},
		{Key: "internal/documentcore/process.go", Reason: "its own scratch folder only"},
		{Key: "internal/visualscreen/ocr_tesseract.go", Reason: "its own scratch folder only"},
		{Key: "internal/layeredfs/adapter/viewconfine/viewconfine.go", Reason: "a probe of what a worker is denied; it runs no project code"},
		{Key: "internal/testsetup/confine/refusals.go", Reason: "a readiness probe in a temporary folder"},
		{Key: "internal/session/sandbox_write_root_broker.go", Reason: "facts for a review card; starts nothing"},
		{Key: "internal/session/sandbox_read_path_broker.go", Reason: "facts for a review card; starts nothing"},
		{Key: "internal/session/sandbox_local_network_broker.go", Reason: "facts for a review card; starts nothing"},
	},
	Check: func(r *invariants.Run) {
		sites := 0
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !hasKey(lit, "Roots") || !namesType(r, f, lit.Type, "internal/confine", "Request") &&
					!namesType(r, f, lit.Type, "internal/confine", "Confinement") && !namesType(r, f, lit.Type, "internal/hitl", "ActionConfineInputs") {
					return true
				}
				sites++
				if !hasKey(lit, "WriteRules") && !r.Exempt(f.Rel) {
					r.ReportAt(lit.Pos(), "starts a program over attached folders without their write rules")
				}
				return true
			})
		}
		r.Expect(sites, "launch boundaries over folders")
	},
}, {
	// The toolchain catalog is the one definition of toolchain cache, opt-out
	// and home variables and of residual state paths; code reads them from it.
	Name:    "toolchain-facts-come-from-the-catalog",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolchain", "All")},
	Exempt:  []invariants.Exemption{{Key: "internal/toolchain/catalog.generated.go", Reason: "the table generated from the catalog is its compiled form"}},
	Check: func(r *invariants.Run) {
		needles := toolchainFacts()
		r.Expect(len(needles), "toolchain facts")
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				for _, needle := range needles {
					if containsToken(value, needle) && !r.Exempt(f.Rel) {
						r.ReportAt(lit.Pos(), "names the toolchain fact %s: read it from internal/toolchain", needle)
					}
				}
			})
		}
	},
}}

func literalRoots(lit *ast.CompositeLit) bool {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Roots" {
			continue
		}
		if slice, ok := kv.Value.(*ast.CompositeLit); ok {
			for _, e := range slice.Elts {
				if bl, ok := e.(*ast.BasicLit); ok && bl.Kind == token.STRING {
					return true
				}
			}
		}
	}
	return false
}

func toolchainFacts() []string {
	var facts []string
	for _, tc := range toolchain.All() {
		for _, v := range slices.Concat(tc.CacheEnvironment, tc.OptOutEnvironment) {
			facts = append(facts, v.Name)
		}
		if tc.HomeEnvironment != "" {
			facts = append(facts, tc.HomeEnvironment)
		}
		for _, residual := range tc.Residual {
			facts = append(facts, residual.Path)
		}
	}
	return facts
}

// containsToken reports needle in value with no identifier character on
// either side.
func containsToken(value, needle string) bool {
	identifier := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	for offset := 0; ; {
		i := strings.Index(value[offset:], needle)
		if i < 0 {
			return false
		}
		start, end := offset+i, offset+i+len(needle)
		if (start == 0 || !identifier(value[start-1])) && (end == len(value) || !identifier(value[end])) {
			return true
		}
		offset = start + 1
	}
}
