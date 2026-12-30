// Package rejectinventory is a type-checked inventory of structured reject
// emission sites: the codes each site can emit, the decision that controls it,
// and the typed producers of that decision's inputs.
package rejectinventory

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"

	"github.com/lycaon/lycaon/test/contract/internal/guidancescan"
)

// Kind names the syntactic form of an emission.
type Kind string

const (
	KindCarrierLiteral Kind = "carrier_literal"
	KindCarrierAssign  Kind = "carrier_code_assign"
	KindForwarderCall  Kind = "forwarder_call"
	KindSafecmdReject  Kind = "safecmd_reject"
)

// Site is one emission whose code is resolved, an open family, or read from
// another carrier value.
type Site struct {
	Codes     []string
	Outcome   Outcome
	Kind      Kind
	Rel       string
	line      int
	Func      string
	Target    string
	Branches  []string `json:",omitempty"`
	Upstream  string
	Authority bool
	Decisions []DecisionContext
}

// Location identifies the source in diagnostics. Witness selection uses the typed decision.
func (s Site) Location() string {
	return fmt.Sprintf("%s:%d", s.Rel, s.line)
}

// Unresolved is an emission whose code has no finite typed producer.
type Unresolved struct {
	Rel    string
	Line   int
	Func   string
	Expr   string
	Kind   Kind
	Reason string
}

// Inventory lists every recognized emission under the scanned packages.
type Inventory struct {
	Sites      []Site
	Unresolved []Unresolved
}

// Enumerator lists the finite codes a serialized-data producer can hold,
// using that data's production loader.
type Enumerator func() ([]string, error)

// Options selects the scanned packages and the loaders for codes authored in
// serialized data, keyed by the declaring field ("<pkg path>.<Type>.<Field>").
type Options struct {
	Patterns []string
	Decoded  map[string]Enumerator
	// Relays are record fields that only copy a code an inventoried emission
	// already produced, such as a settled receipt's failure code. A read of
	// one forwards that emission.
	Relays []string
}

var cache sync.Map // root|patterns|decoded keys → *cacheEntry

type cacheEntry struct {
	once sync.Once
	inv  Inventory
	err  error
}

// Scan inventories reject emissions in the packages opts selects, relative to
// root. The result is cached per root, pattern set and decoded producer set.
func Scan(root string, opts Options) (Inventory, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return Inventory{}, err
	}
	decoded := make([]string, 0, len(opts.Decoded))
	for key := range opts.Decoded {
		decoded = append(decoded, key)
	}
	slices.Sort(decoded)
	raw, _ := cache.LoadOrStore(abs+"|"+strings.Join(opts.Patterns, ",")+"|"+strings.Join(decoded, ",")+"|"+strings.Join(opts.Relays, ","), &cacheEntry{})
	entry := raw.(*cacheEntry)
	entry.once.Do(func() { entry.inv, entry.err = build(abs, opts) })
	return entry.inv, entry.err
}

type scan struct {
	root     string
	pkgs     []*packages.Package
	carriers map[string]bool
	// forwarders maps a function to the parameter position it hands on as a code.
	forwarders map[string]forwarder
	decls      map[string]funcDecl
	callers    map[string][]callSite
	// interfaceMethods are the interface methods some scanned code calls.
	interfaceMethods map[string]*types.Func
	fieldWrites      map[string][]fieldWrite
	nodes            nodeMemo
	locals           map[*types.Var][]Input
	decoded          map[string]Enumerator
	relays           []string
}

type forwarder struct {
	index     int
	authority bool
	decl      funcDecl
	node      ast.Node
}

type funcDecl struct {
	pkg  *packages.Package
	file *ast.File
	decl *ast.FuncDecl
}

const safecmdPath = "github.com/lycaon/lycaon/internal/tools/safecmd"

func build(root string, opts Options) (Inventory, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports,
		Dir: root,
	}
	// Imported export data can omit source positions for generated policy codes.
	patterns := append(slices.Clone(opts.Patterns), policyCodeTree)
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return Inventory{}, err
	}
	s := &scan{
		root: root, carriers: map[string]bool{}, forwarders: map[string]forwarder{},
		decls: map[string]funcDecl{}, fieldWrites: map[string][]fieldWrite{}, nodes: nodeMemo{memo: map[string]resolution{}, active: map[string]int{}}, locals: map[*types.Var][]Input{},
		decoded: opts.Decoded, relays: opts.Relays,
	}
	seen := map[*types.Package]bool{}
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			return Inventory{}, fmt.Errorf("load %s: %w", p.PkgPath, p.Errors[0])
		}
		s.pkgs = append(s.pkgs, p)
		s.collectCarriers(p.Types, seen)
		for _, f := range p.Syntax {
			for _, d := range f.Decls {
				if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
					if fn, ok := p.TypesInfo.Defs[fd.Name].(*types.Func); ok {
						s.decls[fn.FullName()] = funcDecl{pkg: p, file: f, decl: fd}
					}
				}
			}
		}
	}
	s.findForwarders()
	s.indexCallers()
	return s.inventory(), nil
}

// collectCarriers finds reject carriers in pkg and everything it imports:
// struct types with Code and Data fields whose pointer has an Error method.
func (s *scan) collectCarriers(pkg *types.Package, seen map[*types.Package]bool) {
	if pkg == nil || seen[pkg] {
		return
	}
	seen[pkg] = true
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok || !hasStructField(st, "Code") || !hasStructField(st, "Data") {
			continue
		}
		if ms := types.NewMethodSet(types.NewPointer(tn.Type())); ms.Lookup(pkg, "Error") != nil {
			s.carriers[typeKey(tn)] = true
		}
	}
	for _, imp := range pkg.Imports() {
		s.collectCarriers(imp, seen)
	}
}

func hasStructField(st *types.Struct, name string) bool {
	for i := 0; i < st.NumFields(); i++ {
		if st.Field(i).Name() == name {
			return true
		}
	}
	return false
}

func typeKey(tn *types.TypeName) string {
	if tn == nil || tn.Pkg() == nil {
		return ""
	}
	return tn.Pkg().Path() + "." + tn.Name()
}

func namedOf(t types.Type) *types.TypeName {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := t.(*types.Named); ok {
		return named.Obj()
	}
	return nil
}

func (s *scan) isCarrier(t types.Type) bool {
	return s.carriers[typeKey(namedOf(t))]
}

func (s *scan) inventory() Inventory {
	var inv Inventory
	keys := make([]string, 0, len(s.decls))
	for key := range s.decls {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		d := s.decls[key]
		_, isForwarder := s.forwarders[key]
		rel, err := filepath.Rel(s.root, d.pkg.Fset.Position(d.decl.Pos()).Filename)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		ast.Inspect(d.decl.Body, func(n ast.Node) bool {
			for _, em := range s.emissionsOf(d.pkg, n) {
				if _, isParam := paramIndex(d.pkg, d.decl, em.code); isParam && isForwarder {
					continue
				}
				s.record(&inv, d, key, rel, n, em)
			}
			return true
		})
	}
	return inv
}

func (s *scan) record(inv *Inventory, d funcDecl, key, rel string, n ast.Node, em emission) {
	line := d.pkg.Fset.Position(n.Pos()).Line
	var res resolution
	if em.resultIndex > 0 {
		if call, ok := ast.Unparen(stripConversion(d.pkg, em.code)).(*ast.CallExpr); ok {
			res = s.resolveCall(d, call, em.resultIndex, 0)
		} else {
			res = unresolved("multi-value assignment RHS is not a call expression")
		}
	} else {
		res = s.resolve(d, em.code, 0)
	}
	if em.authority && res.outcome == OutcomeForwardedCarrier {
		// A nested carrier belongs to a specific record field. Resolve only
		// that field's writers, so other records cannot supply its codes.
		if code, ok := ast.Unparen(em.code).(*ast.SelectorExpr); ok && code.Sel.Name == "Code" {
			if field, ok := ast.Unparen(code.X).(*ast.SelectorExpr); ok {
				if sel := d.pkg.TypesInfo.Selections[field]; sel != nil && sel.Kind() == types.FieldVal {
					res = s.resolveFieldProducers(declaringType(sel), field.Sel.Name)
				}
			}
		}
	}
	if res.outcome == OutcomeUnresolved {
		inv.Unresolved = append(inv.Unresolved, Unresolved{
			Rel: rel, Line: line, Func: key, Expr: types.ExprString(em.code), Kind: em.kind, Reason: res.reason,
		})
		return
	}
	site := Site{
		Outcome: res.outcome, Kind: em.kind, Rel: rel, line: line,
		Func: key, Target: em.target, Upstream: res.upstream, Authority: em.authority,
	}
	for _, code := range res.codes {
		if guidancescan.HintCodeShape.MatchString(code) && !slices.Contains(site.Codes, code) {
			site.Codes = append(site.Codes, code)
			site.Authority = site.Authority || authorityCode(code)
		}
	}
	slices.Sort(site.Codes)
	if site.Authority {
		site.Branches = enclosingBranches(d, n)
		site.Decisions = s.decisionContexts(d, n, em, 0)
	}
	inv.Sites = append(inv.Sites, site)
}

func position(p *packages.Package, root string, pos token.Pos) (string, int) {
	at := p.Fset.Position(pos)
	rel, err := filepath.Rel(root, at.Filename)
	if err != nil {
		rel = at.Filename
	}
	return rel, at.Line
}
