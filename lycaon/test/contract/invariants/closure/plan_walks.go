package closure

import (
	"context"
	"fmt"
	"go/ast"
	"go/types"
	"reflect"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const commandPlanPackage = "internal/commandsurface"

// planWalks are the functions that go over a whole command plan. The walk is
// what every reader of plans uses; the copy must share nothing with its
// original.
var planWalks = []string{"WalkPlan", "cloneStatements"}

var planWalkRules = []invariants.Invariant{{
	Name:  "plan-walks-enter-whatever-holds-a-command",
	Claim: "A walk over a command plan reads each field of the plan's types through which a statement can be reached.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandPlanPackage, "Statement"), invariants.Func(commandPlanPackage, planWalks[0]), invariants.Func(commandPlanPackage, planWalks[1]),
	},
	Check: func(r *invariants.Run) {
		pkg := r.TypedPackage(commandPlanPackage)
		holders := newPlanTypes(pkg.Types).holders("Statement")
		r.Expect(len(holders), "plan fields that can hold a statement")
		for _, name := range planWalks {
			read := fieldsReadFrom(pkg, name)
			for _, holder := range holders {
				if !read[holder.field] {
					r.ReportAt(holder.field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: name + ":" + holder.place()}, "%s never enters %s, which can hold a command", name, holder.place())
				}
			}
		}
	},
}, {
	Name:  "reference-forms-cover-the-grammar",
	Claim: "The forms that compare a checked program with the one that runs put a variable reference at every place the plan's types can hold one.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandPlanPackage, "Statement"), invariants.Decl(commandPlanPackage, "ParameterPart"),
	},
	Check: func(r *invariants.Run) {
		reached := map[string]bool{}
		for _, form := range commandsurfacetest.ReferenceForms() {
			plan, err := parsedPlan(strings.ReplaceAll(form, commandsurfacetest.Reference, "$folder"))
			r.Must(err)
			placesOf(reflect.ValueOf(plan), "folder", nil, reached)
		}
		holders := newPlanTypes(r.TypedPackage(commandPlanPackage).Types).holders("ParameterPart")
		r.Expect(len(holders), "plan fields that can hold a variable reference")
		for _, holder := range holders {
			if place := holder.place(); !reached[place] {
				r.ReportAt(holder.field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: place}, "no reference form puts a variable into %s", place)
			}
		}
	},
}}

func parsedPlan(source string) ([]commandsurface.Statement, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil, err
	}
	parsed, err := commandsurface.ParseAdmitted(context.Background(), memory, []byte(source), commandsurface.ParseOptions{SourceName: "form"})
	if err != nil {
		return nil, fmt.Errorf("%q: %w", source, err)
	}
	defer func() { _ = parsed.Close() }()
	lease, err := parsed.SnapshotWithMemory(context.Background(), memory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lease.Close() }()
	return lease.Plan.Statements, nil
}

// placesOf marks the fields on every way from the value to a reference to the
// variable.
func placesOf(value reflect.Value, variable string, way []string, reached map[string]bool) {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !value.IsNil() {
			placesOf(value.Elem(), variable, way, reached)
		}
	case reflect.Slice:
		for i := range value.Len() {
			placesOf(value.Index(i), variable, way, reached)
		}
	case reflect.Struct:
		if part, ok := value.Interface().(commandsurface.ParameterPart); ok && part.Name == variable {
			for _, place := range way {
				reached[place] = true
			}
		}
		for i := range value.NumField() {
			placesOf(value.Field(i), variable, append(way[:len(way):len(way)], value.Type().Name()+"."+value.Type().Field(i).Name), reached)
		}
	default:
		// Any other kind holds no reference.
	}
}

// planTypes relates the types a statement is built from.
type planTypes struct {
	root  types.Type
	named []*types.Named
}

type planField struct {
	typeName string
	field    *types.Var
}

func (f planField) place() string { return f.typeName + "." + f.field.Name() }

func newPlanTypes(pkg *types.Package) planTypes {
	plan := planTypes{root: pkg.Scope().Lookup("Statement").Type()}
	for _, name := range pkg.Scope().Names() {
		if decl, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok && !decl.IsAlias() {
			if named, ok := decl.Type().(*types.Named); ok && named.TypeParams().Len() == 0 {
				plan.named = append(plan.named, named)
			}
		}
	}
	return plan
}

// parts are the plan types a field's type leads to: a node interface leads to
// each of its kinds.
func (p planTypes) parts(typ types.Type) []*types.Named {
	switch typ := types.Unalias(typ).(type) {
	case *types.Pointer:
		return p.parts(typ.Elem())
	case *types.Slice:
		return p.parts(typ.Elem())
	case *types.Array:
		return p.parts(typ.Elem())
	case *types.Map:
		return append(p.parts(typ.Key()), p.parts(typ.Elem())...)
	case *types.Named:
		node, ok := typ.Underlying().(*types.Interface)
		if !ok {
			if slices.Contains(p.named, typ) {
				return []*types.Named{typ}
			}
			return nil
		}
		var kinds []*types.Named
		for _, named := range p.named {
			if !types.IsInterface(named) && node.NumMethods() > 0 && types.Implements(named, node) {
				kinds = append(kinds, named)
			}
		}
		return kinds
	}
	return nil
}

func structFields(named *types.Named) []*types.Var {
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	return slices.Collect(st.Fields())
}

// holders lists the fields, of all types a statement is built from, through
// which the named type can be reached.
func (p planTypes) holders(target string) []planField {
	var built []*types.Named
	for next := p.parts(p.root); len(next) > 0; next = next[1:] {
		if slices.Contains(built, next[0]) {
			continue
		}
		built = append(built, next[0])
		for _, field := range structFields(next[0]) {
			next = append(next, p.parts(field.Type())...)
		}
	}
	holds := map[*types.Named]bool{}
	for _, named := range built {
		holds[named] = named.Obj().Name() == target
	}
	leads := func(field *types.Var) bool {
		return slices.ContainsFunc(p.parts(field.Type()), func(part *types.Named) bool { return holds[part] })
	}
	for changed := true; changed; {
		changed = false
		for _, named := range built {
			if !holds[named] && slices.ContainsFunc(structFields(named), leads) {
				holds[named], changed = true, true
			}
		}
	}
	var out []planField
	for _, named := range built {
		for _, field := range structFields(named) {
			if leads(field) {
				out = append(out, planField{typeName: named.Obj().Name(), field: field})
			}
		}
	}
	return out
}

// fieldsReadFrom collects the fields that a function and the functions of its
// package it uses select.
func fieldsReadFrom(pkg *invariants.TypedPackage, name string) map[*types.Var]bool {
	bodies := map[types.Object]*ast.BlockStmt{}
	for _, file := range pkg.Syntax() {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				bodies[pkg.Info.Defs[fn.Name]] = fn.Body
			}
		}
	}
	read, seen := map[*types.Var]bool{}, map[types.Object]bool{}
	var visit func(types.Object)
	visit = func(fn types.Object) {
		if seen[fn] || bodies[fn] == nil {
			return
		}
		seen[fn] = true
		ast.Inspect(bodies[fn], func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			switch used := pkg.Info.Uses[id].(type) {
			case *types.Var:
				read[used] = used.IsField()
			case *types.Func:
				visit(used)
			}
			return true
		})
	}
	visit(pkg.Types.Scope().Lookup(name))
	return read
}
