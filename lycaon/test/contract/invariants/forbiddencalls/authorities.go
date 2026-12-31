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
	// A resolved netip.Addr needs no authority.
	Name:    "loopback-from-a-name-has-one-authority",
	Claim:   "Loopback decided from a host string has one authority, internal/egress.",
	Anchors: []invariants.Anchor{invariants.Func("internal/egress", "SyntacticLoopback"), invariants.Func("internal/egress", "LoopbackLiteral")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/egress/loopback.go", Reason: "defines the shared name and literal loopback predicates"},
		{Call: "check", Finding: "violation", Key: "internal/hostproxy/policy.go", Reason: "proxy bypass also treats the RFC 6761 *.localhost names as local, which suits skipping a proxy and not deciding what to bind"},
		{Call: "check", Finding: "violation", Key: "internal/projectstack/doclinks.go", Reason: "asks whether a documentation URL is public, covering private, unspecified and link-local ranges too"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			pos := loopbackPredicate(f.Syntax())
			if !pos.IsValid() {
				continue
			}
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s decides loopback from a host string: use egress.SyntacticLoopback for a name, egress.LoopbackLiteral for an address literal", f.Rel)
		}
	},
}, {
	// EvalSymlinks sees neither the /System/Volumes/Data firmlink nor a
	// case-insensitive volume.
	Name:    "path-identity-has-one-authority",
	Claim:   "Classification uses fspath.CanonicalPath so path aliases cannot split identity.",
	Anchors: []invariants.Anchor{invariants.Func("internal/fspath", "CanonicalPath")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/projectsource/source_lifecycle.go", Reason: "lifecycle writes reject dangling parent links and retain the selected directory entry"},
	},
	Check: func(r *invariants.Run) {
		classifiers := []string{
			"github.com/lycaon/lycaon/internal/sensitivepath",
			"github.com/lycaon/lycaon/internal/settingsoverlay",
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			pos := filepathRef(r, f, f.Syntax(), "EvalSymlinks")
			if !pos.IsValid() {
				continue
			}
			for _, p := range classifiers {
				if f.Imports(p) {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s consults %s and resolves paths itself; use fspath.CanonicalPath", f.Rel, p)
					break
				}
			}
			if resolvesByClimbing(r, f) {
				r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s resolves a missing path tail by climbing parents; use fspath.CanonicalPath", f.Rel)
			}
		}
	},
}}

// filepathRef locates a path/filepath.name reference below node.
func filepathRef(r *invariants.Run, f *invariants.GoFile, node ast.Node, name string) token.Pos {
	var found token.Pos
	r.RefsTo(f, node, func(ref invariants.Reference) {
		if !found.IsValid() {
			found = ref.Pos
		}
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
		found = found || filepathRef(r, f, body, "EvalSymlinks").IsValid() && filepathRef(r, f, body, "Dir").IsValid()
		return !found
	})
	return found
}

// loopbackPredicate finds predicates that infer loopback from a name.
// Predicates over resolved addresses are outside this rule.
func loopbackPredicate(f *ast.File) token.Pos {
	var found token.Pos
	ast.Inspect(f, func(n ast.Node) bool {
		if found.IsValid() {
			return false
		}
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !takesAName(fn) || !returnsBool(fn) {
			return true
		}
		if bodyDecidesLoopback(fn.Body) {
			found = fn.Pos()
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
	{Call: "check", Finding: "violation", Key: "internal/tools/native/command/command_exec.go", Reason: "commandConfineRoots(tctx, extraWriteRoots): host-selected root, attached roots and the approved chat write-root overlay"},
	{Call: "check", Finding: "violation", Key: "internal/tools/native/terminal/session_open.go", Reason: "tools.ConfineRootsForAction(tctx): host provenance only"},
	{Call: "check", Finding: "violation", Key: "internal/tools/safecmd/safecmd.go", Reason: "Confine(roots) wrapper; callers supply session roots"},
	{Call: "check", Finding: "violation", Key: "internal/mcp/connector.go", Reason: "stdioConfinement(roots): server spawn roots from the session, never from tool arguments"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled_confinement.go", Reason: "bundled OpenGrep: project read-only plus the exact host output root, network denied, mandatory application"},
	{Call: "check", Finding: "violation", Key: "internal/confine/confine.go", Reason: "DefaultConfinement and the profile builders themselves"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/check_repo.go", Reason: "Git over a check repository: only that scratch folder writable, the retained objects readable, network denied, mandatory application"},
	{Call: "check", Finding: "violation", Key: "internal/documentcore/process.go", Reason: "native document core: only its own scratch root, network denied, mandatory application"},
	{Call: "check", Finding: "violation", Key: "internal/visualscreen/ocr_tesseract.go", Reason: "bundled OCR engine: only its own per-image scratch root, network denied, mandatory application"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/viewconfine/viewconfine.go", Reason: "workerBox(view roots): a worker's shape, to prove denial; host-derived roots only, network denied"},
	{Call: "check", Finding: "violation", Key: "internal/testsetup/confine/refusals.go", Reason: "test fixture probe verifying sandbox refusal stream readiness in a temporary directory"},
	{Call: "check", Finding: "violation", Key: "internal/exec/prepared.go", Reason: "Confinement{HostExecution: true}: no roots; the explicit host disposition when a launch plan carries no agent boundary"},
}

var confinement = []invariants.Invariant{{
	Name:    "write-root-producers-share-one-predicate",
	Claim:   "Execution boundaries consult one refusal predicate, and durable roots never come from a string literal.",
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
					if invariants.TypeName(node.Type) == "Confinement" && literalRoots(node) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "Confinement.Roots built from a string literal; roots come through AttachedWriteRootRefused gates")
					}
				}
				return true
			})
		}
		if !consulted {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "internal/confine never consults AttachedWriteRootRefused")
		}
	},
}, {
	Name:    "confinement-producers-are-inventoried",
	Claim:   "Every file that builds a confinement is reviewed with its roots' provenance; new producers route roots through tools.ConfineRootsForAction.",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "DefaultConfinement"), invariants.Func("internal/tools", "ConfineRootsForAction")},
	Exempt:  confinementProducers,
	Check: func(r *invariants.Run) {
		confinementTargets := []invariants.Identity{
			{Pkg: "github.com/lycaon/lycaon/internal/confine", Name: "DefaultConfinement"},
			{Pkg: "github.com/lycaon/lycaon/internal/mcp", Name: "stdioConfinement"},
			{Pkg: "github.com/lycaon/lycaon/internal/tools/safecmd", Name: "Confine"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			var produces token.Pos
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if !produces.IsValid() {
					produces = ref.Pos
				}
			}, confinementTargets...)
			if !produces.IsValid() {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					if lit, ok := n.(*ast.CompositeLit); ok && invariants.TypeName(lit.Type) == "Confinement" {
						produces = lit.Pos()
					}
					return !produces.IsValid()
				})
			}
			if produces.IsValid() {
				r.ReportAt(produces, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s builds a confinement outside the reviewed producers", f.Rel)
			}
		}
	},
}, {
	Name:    "toolchain-facts-come-from-the-catalog",
	Claim:   "The toolchain catalog alone names toolchain cache, opt-out and home variables and residual state paths, so a second copy cannot drift from it.",
	Anchors: []invariants.Anchor{invariants.Func("internal/toolchain", "All")},
	Exempt:  []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/toolchain/catalog.generated.go", Reason: "the table generated from the catalog is its compiled form"}},
	Check: func(r *invariants.Run) {
		needles := toolchainFacts()
		r.Expect(len(needles), "toolchain facts")
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				for _, needle := range needles {
					if containsToken(value, needle) {
						r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "names the toolchain fact %s: read it from internal/toolchain", needle)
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
