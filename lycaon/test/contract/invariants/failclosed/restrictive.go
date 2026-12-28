package failclosed

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const vocabDir = "docs/openapi/vocab"

// restrictiveVocab is the part of a vocabulary file that names its Go type and
// its restrictive value.
type restrictiveVocab struct {
	Name        string `yaml:"name"`
	GoPackage   string `yaml:"go_package"`
	GoType      string `yaml:"go_type"`
	Restrictive string `yaml:"restrictive"`
}

// restrictiveTypes returns the Go type of every vocabulary that declares a
// restrictive value, keyed by the vocabulary name.
func restrictiveTypes(r *invariants.Run) map[string]*types.Named {
	out := map[string]*types.Named{}
	for _, rel := range r.Glob(vocabDir + "/*.yaml") {
		var vocab restrictiveVocab
		r.Must(yaml.Unmarshal(r.Bytes(rel), &vocab))
		if strings.TrimSpace(vocab.Restrictive) == "" {
			continue
		}
		dir := "pkg/api"
		if vocab.GoPackage != "" {
			dir = strings.TrimPrefix(path.Clean(vocab.GoPackage), "lycaon/")
		}
		name := vocab.Name
		if vocab.GoType != "" {
			name = vocab.GoType
		}
		obj, ok := r.TypedPackage(dir).Types.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			r.Fatalf("%s declares a restrictive value, but %s.%s is not a type", rel, dir, name)
		}
		named, ok := obj.Type().(*types.Named)
		if !ok {
			r.Fatalf("%s.%s is not a named type", dir, name)
		}
		out[vocab.Name] = named
	}
	r.Expect(len(out), "vocabularies that declare a restrictive value")
	return out
}

// A decision on a vocabulary that declares a restrictive value sees only
// declared values: every switch on such a value, comparison of one with a
// constant, and map lookup keyed by one reads it through its generated
// Effective method, which turns an unset, retired or undeclared value into
// the restrictive one. Equality between two values is identity, not a
// decision, and is left alone.
func restrictiveVocabulariesDecideOnEffectiveValues(r *invariants.Run) {
	restrictive := restrictiveTypes(r)
	isRestrictive := func(t types.Type) bool {
		named, ok := types.Unalias(t).(*types.Named)
		if !ok {
			return false
		}
		for _, want := range restrictive {
			if named.Obj() == want.Obj() {
				return true
			}
		}
		return false
	}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for i, file := range pkg.Syntax() {
			if ast.IsGenerated(file) {
				continue
			}
			rel := pkg.Files[i].Rel
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				d := decisionScan{pkg: pkg, isRestrictive: isRestrictive}
				d.collectEffectiveLocals(fn.Body)
				sites := d.rawDecisions(fn.Body)
				if len(sites) == 0 {
					continue
				}
				key := rel + ":" + fn.Name.Name
				if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					continue
				}
				for _, site := range sites {
					r.ReportAt(site.pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(site.pos)}, "%s decides on a raw %s; read it through Effective so an unset or undeclared value takes the restrictive reading", fn.Name.Name, site.typ)
				}
			}
		}
	}
}

type decisionSite struct {
	pos token.Pos
	typ string
}

type decisionScan struct {
	pkg           *invariants.TypedPackage
	isRestrictive func(types.Type) bool
	// effective holds locals whose only assignment is an Effective result.
	effective map[*types.Var]bool
}

// isEffectiveCall reports a call of the Effective method of a restrictive type.
func (d *decisionScan) isEffectiveCall(expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	fn, _ := typeutil.Callee(d.pkg.Info, call).(*types.Func)
	if fn == nil || fn.Name() != "Effective" {
		return false
	}
	recv := fn.Signature().Recv()
	return recv != nil && d.isRestrictive(recv.Type())
}

func (d *decisionScan) collectEffectiveLocals(body *ast.BlockStmt) {
	d.effective = map[*types.Var]bool{}
	tainted := map[*types.Var]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				v := d.localVar(id)
				if v == nil {
					continue
				}
				if s.Tok == token.DEFINE && len(s.Lhs) == len(s.Rhs) && d.isEffectiveCall(s.Rhs[i]) && d.pkg.Info.Defs[id] != nil {
					d.effective[v] = true
					continue
				}
				tainted[v] = true
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				if v, ok := d.pkg.Info.Defs[id].(*types.Var); ok && len(s.Values) == len(s.Names) && d.isEffectiveCall(s.Values[i]) {
					d.effective[v] = true
				}
			}
		case *ast.UnaryExpr:
			if s.Op == token.AND {
				if id, ok := ast.Unparen(s.X).(*ast.Ident); ok {
					if v := d.localVar(id); v != nil {
						tainted[v] = true
					}
				}
			}
		}
		return true
	})
	for v := range tainted {
		delete(d.effective, v)
	}
}

func (d *decisionScan) localVar(id *ast.Ident) *types.Var {
	if v, ok := d.pkg.Info.Defs[id].(*types.Var); ok {
		return v
	}
	v, _ := d.pkg.Info.Uses[id].(*types.Var)
	return v
}

// effectiveOperand reports a value already read through Effective.
func (d *decisionScan) effectiveOperand(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if d.isEffectiveCall(expr) {
		return true
	}
	id, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}
	v, ok := d.pkg.Info.Uses[id].(*types.Var)
	return ok && d.effective[v]
}

func (d *decisionScan) constant(expr ast.Expr) bool {
	return d.pkg.Info.Types[expr].Value != nil
}

func (d *decisionScan) restrictiveRaw(expr ast.Expr) bool {
	tv, ok := d.pkg.Info.Types[expr]
	return ok && tv.Value == nil && d.isRestrictive(tv.Type) && !d.effectiveOperand(expr)
}

func (d *decisionScan) rawDecisions(body *ast.BlockStmt) []decisionSite {
	var out []decisionSite
	add := func(expr ast.Expr) {
		out = append(out, decisionSite{pos: expr.Pos(), typ: types.TypeString(d.pkg.Info.TypeOf(expr), types.RelativeTo(d.pkg.Types))})
	}
	stored := map[ast.Expr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if assign, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range assign.Lhs {
				stored[ast.Unparen(lhs)] = true
			}
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.SwitchStmt:
			if s.Tag != nil && d.restrictiveRaw(s.Tag) {
				add(s.Tag)
			}
		case *ast.BinaryExpr:
			if s.Op != token.EQL && s.Op != token.NEQ {
				return true
			}
			switch {
			case d.constant(s.Y) && d.restrictiveRaw(s.X):
				add(s.X)
			case d.constant(s.X) && d.restrictiveRaw(s.Y):
				add(s.Y)
			}
		case *ast.IndexExpr:
			if stored[s] {
				return true
			}
			if t := d.pkg.Info.TypeOf(s.X); t != nil {
				if m, ok := t.Underlying().(*types.Map); ok && d.isRestrictive(m.Key()) && d.restrictiveRaw(s.Index) {
					add(s.Index)
				}
			}
		}
		return true
	})
	return out
}
