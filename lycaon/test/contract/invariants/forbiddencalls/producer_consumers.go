package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const modelcallDir = "internal/llm/modelcall"

// producerConsumers holds every production dispatch that names a session
// producer to the producer registry: a RegistrySummarizer, or a RequestDebug
// naming a ProducerKind. A constant kind must be registered, a constant
// purpose beside it must be that kind's purpose, and a summarizer naming only
// a constant purpose must name a registered one. A kind chosen at run time is
// refused at dispatch instead.
var producerConsumers = []invariants.Invariant{{
	Name:  "producer-consumers-name-registered-producers",
	Claim: "Every model request made for a session names a registered producer and its declared purpose.",
	Anchors: []invariants.Anchor{
		invariants.Decl(modelcallDir, "registeredSessionProducers"),
		invariants.Decl(modelcallDir, "SessionProducerKind"),
		invariants.Decl(modelcallDir, "RequestDebug"),
		invariants.Decl(llmDir, "RegistrySummarizer"),
	},
	Check: func(r *invariants.Run) {
		constants := producerKindConstants(r)
		registered, purposes := registeredProducers(r, constants)
		consumers := 0
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					lit, ok := n.(*ast.CompositeLit)
					if !ok {
						return true
					}
					summarizer := namesType(r, f, lit.Type, llmDir, "RegistrySummarizer")
					if !summarizer && !namesType(r, f, lit.Type, modelcallDir, "RequestDebug") {
						return true
					}
					purpose, hasPurpose, kindExpr := producerFields(pkg.Info, lit, "ProducerKind")
					if kindExpr == nil {
						if summarizer && hasPurpose {
							consumers++
							if !purposes[purpose] {
								r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "summarizer purpose %q is not a registered producer purpose", purpose)
							}
						}
						return true
					}
					name, constant := kindConstant(r, pkg.Info, f, kindExpr, constants)
					if !constant {
						return true
					}
					consumers++
					want, ok := registered[name]
					if !ok {
						r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "producer %s is not registered", name)
						return true
					}
					if hasPurpose && purpose != want {
						r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "purpose %q beside producer %s, whose registered purpose is %q", purpose, name, want)
					}
					return true
				})
			}
		}
		r.Expect(consumers, "producer consumers in production code")
	},
}}

// producerKindConstants maps each SessionProducerKind constant to its value.
func producerKindConstants(r *invariants.Run) map[string]string {
	out := map[string]string{}
	for _, f := range r.GoFiles(invariants.Production, modelcallDir) {
		if f.Dir != modelcallDir {
			continue
		}
		for _, decl := range f.Syntax().Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || invariants.TypeName(vs.Type) != "SessionProducerKind" {
					continue
				}
				for i, name := range vs.Names {
					if i < len(vs.Values) {
						if value, ok := invariants.LiteralString(vs.Values[i]); ok {
							out[name.Name] = value
						}
					}
				}
			}
		}
	}
	r.Expect(len(out), "SessionProducerKind constants")
	return out
}

// registeredProducers reads registeredSessionProducers: each registered kind
// constant's purpose, and the set of registered purposes.
func registeredProducers(r *invariants.Run, constants map[string]string) (map[string]string, map[string]bool) {
	decl := r.Declaration(modelcallDir, "registeredSessionProducers")
	info := r.TypedPackage(modelcallDir).Info
	kinds, purposes := map[string]string{}, map[string]bool{}
	ast.Inspect(decl.Node, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		purpose, hasPurpose, kindExpr := producerFields(info, lit, "Kind")
		id, ok := kindExpr.(*ast.Ident)
		if !ok {
			return true
		}
		if _, declared := constants[id.Name]; !declared {
			r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: id.Name}, "registered producer %s is not a SessionProducerKind constant", id.Name)
			return true
		}
		if !hasPurpose {
			r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: id.Name}, "registered producer %s declares no constant purpose", id.Name)
			return true
		}
		kinds[id.Name] = purpose
		purposes[purpose] = true
		return false
	})
	r.Expect(len(kinds), "registered session producers")
	return kinds, purposes
}

// namesType reports whether expr is dir's type name, written bare inside dir
// or qualified through an import of dir.
func namesType(r *invariants.Run, f *invariants.GoFile, expr ast.Expr, dir, name string) bool {
	if id, ok := expr.(*ast.Ident); ok {
		return f.Dir == dir && id.Name == name
	}
	obj, ok := r.Qualified(f, expr)
	return ok && obj.Name == name && strings.HasSuffix(obj.Pkg, "/"+dir)
}

// kindConstant resolves a ProducerKind value to a SessionProducerKind
// constant name when it names one, including local constant aliases.
func kindConstant(r *invariants.Run, info *types.Info, f *invariants.GoFile, expr ast.Expr, constants map[string]string) (string, bool) {
	var name string
	if id, ok := expr.(*ast.Ident); ok && f.Dir == modelcallDir {
		name = id.Name
	} else if obj, ok := r.Qualified(f, expr); ok && strings.HasSuffix(obj.Pkg, "/"+modelcallDir) {
		name = obj.Name
	}
	if _, ok := constants[name]; ok {
		return name, true
	}
	if info != nil {
		if tv, ok := info.Types[ast.Unparen(expr)]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
			if isModuleType(tv.Type, modelcallDir, "SessionProducerKind") {
				val := constant.StringVal(tv.Value)
				for constName, constVal := range constants {
					if constVal == val {
						return constName, true
					}
				}
			}
		}
	}
	return "", false
}

// producerFields returns a literal's constant Purpose and the value of its
// kindField.
func producerFields(info *types.Info, lit *ast.CompositeLit, kindField string) (purpose string, hasPurpose bool, kind ast.Expr) {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch key.Name {
		case "Purpose":
			purpose, hasPurpose = constantString(info, kv.Value)
		case kindField:
			kind = kv.Value
		}
	}
	return purpose, hasPurpose, kind
}

// constantString evaluates expr as a Go string constant using type information.
func constantString(info *types.Info, expr ast.Expr) (string, bool) {
	if info == nil {
		return "", false
	}
	if tv, ok := info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value), true
	}
	return "", false
}
