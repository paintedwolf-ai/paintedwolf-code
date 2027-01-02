package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"slices"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const recordRelationCatalog = "lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml"

var recordWriteEffects = []invariants.Invariant{{
	Name:  "record-write-services-stay-within-effect-class",
	Claim: "A record write service reaches only the effects that its operation declares.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/recordrelations", "All"),
	},
	Check: checkRecordWriteServiceEffects,
}}

func checkRecordWriteServiceEffects(r *invariants.Run) {
	index := newEffectIndex(r.Types())
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			checked++
			index.check(r, string(rel.Name)+"."+op.ID, op.Service, op.Effect)
		}
	}
	r.Expect(checked, "writable record operations checked for effect-class confinement")
}

// effectOpKey uniquely identifies a resolved Go function or method without
// package-fragment or name-prefix heuristics.
type effectOpKey struct {
	pkg  string
	recv string // "" for package-level functions; named type name (e.g. "Client", "Dialer") for methods
	name string
}

func effectSinkTable(module string) map[effectOpKey]recordrelations.EffectClass {
	return map[effectOpKey]recordrelations.EffectClass{
		// Workspace write and process-launch operations.
		{pkg: "os", name: "WriteFile"}:                          recordrelations.EffectWorkspace,
		{pkg: "os", name: "Rename"}:                             recordrelations.EffectWorkspace,
		{pkg: "os", name: "Remove"}:                             recordrelations.EffectWorkspace,
		{pkg: "os", name: "RemoveAll"}:                          recordrelations.EffectWorkspace,
		{pkg: "os", name: "Mkdir"}:                              recordrelations.EffectWorkspace,
		{pkg: "os", name: "MkdirAll"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "Create"}:                             recordrelations.EffectWorkspace,
		{pkg: "os", name: "CreateTemp"}:                         recordrelations.EffectWorkspace,
		{pkg: "os", name: "OpenFile"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "Symlink"}:                            recordrelations.EffectWorkspace,
		{pkg: "os", name: "Link"}:                               recordrelations.EffectWorkspace,
		{pkg: "os", name: "Chmod"}:                              recordrelations.EffectWorkspace,
		{pkg: "os", name: "Chown"}:                              recordrelations.EffectWorkspace,
		{pkg: "os", name: "Truncate"}:                           recordrelations.EffectWorkspace,
		{pkg: "os", name: "StartProcess"}:                       recordrelations.EffectWorkspace,
		{pkg: "os/exec", name: "Command"}:                       recordrelations.EffectWorkspace,
		{pkg: "os/exec", name: "CommandContext"}:                recordrelations.EffectWorkspace,
		{pkg: "os/exec", recv: "Cmd", name: "Run"}:              recordrelations.EffectWorkspace,
		{pkg: "os/exec", recv: "Cmd", name: "Start"}:            recordrelations.EffectWorkspace,
		{pkg: "os/exec", recv: "Cmd", name: "Output"}:           recordrelations.EffectWorkspace,
		{pkg: "os/exec", recv: "Cmd", name: "CombinedOutput"}:   recordrelations.EffectWorkspace,
		{pkg: "syscall", name: "Exec"}:                          recordrelations.EffectWorkspace,
		{pkg: "syscall", name: "ForkExec"}:                      recordrelations.EffectWorkspace,
		{pkg: "syscall", name: "StartProcess"}:                  recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "Replace"}:   recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "WriteFile"}: recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "Remove"}:    recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "RemoveAll"}: recordrelations.EffectWorkspace,
		{pkg: module + "/internal/fseffect", name: "MkdirAll"}:  recordrelations.EffectWorkspace,
		// A read of a workspace file through the held root. An operation that
		// writes the workspace compares the file that it replaces.
		{pkg: module + "/internal/fseffect", name: "OpenRead"}: recordrelations.EffectWorkspace,
		{pkg: "os", recv: "File", name: "Close"}:               recordrelations.EffectWorkspace,

		// Egress operations.
		{pkg: "net/http", name: "Get"}:                              recordrelations.EffectEgress,
		{pkg: "net/http", name: "Post"}:                             recordrelations.EffectEgress,
		{pkg: "net/http", name: "PostForm"}:                         recordrelations.EffectEgress,
		{pkg: "net/http", name: "Head"}:                             recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Do"}:               recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Get"}:              recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Post"}:             recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "PostForm"}:         recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Client", name: "Head"}:             recordrelations.EffectEgress,
		{pkg: "net/http", recv: "Transport", name: "RoundTrip"}:     recordrelations.EffectEgress,
		{pkg: "net/http", recv: "RoundTripper", name: "RoundTrip"}:  recordrelations.EffectEgress,
		{pkg: "net", name: "Dial"}:                                  recordrelations.EffectEgress,
		{pkg: "net", name: "DialTimeout"}:                           recordrelations.EffectEgress,
		{pkg: "net", name: "DialIP"}:                                recordrelations.EffectEgress,
		{pkg: "net", name: "DialTCP"}:                               recordrelations.EffectEgress,
		{pkg: "net", name: "DialUDP"}:                               recordrelations.EffectEgress,
		{pkg: "net", recv: "Dialer", name: "Dial"}:                  recordrelations.EffectEgress,
		{pkg: "net", recv: "Dialer", name: "DialContext"}:           recordrelations.EffectEgress,
		{pkg: module + "/internal/httpaction", name: "Do"}:          recordrelations.EffectEgress,
		{pkg: module + "/internal/egress", name: "PinnedTransport"}: recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Bounded"}:     recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Streaming"}:   recordrelations.EffectEgress,
		{pkg: module + "/internal/httpclient", name: "Download"}:    recordrelations.EffectEgress,

		// A stored message is host state. Its event is described by presenters
		// that are registered while the program starts.
		{pkg: module + "/internal/session/store", name: "appendMessagesTx"}: recordrelations.EffectHostState,

		// Credential operations.
		{pkg: module + "/internal/secretcap", name: "Resolve"}:            recordrelations.EffectCredential,
		{pkg: module + "/internal/secretcap", recv: "Vault", name: "Get"}: recordrelations.EffectCredential,
		{pkg: module + "/internal/secrets", name: "Resolve"}:              recordrelations.EffectCredential,
	}
}

// pureExternalPackages is the closed set of external packages whose functions
// carry no workspace, egress, process-launch, or credential side effects.
// Calls into any other external package (not listed here or in pureExternalOps)
// are rejected as unproved external effects.
var pureExternalPackages = map[string]bool{
	"bytes":                  true,
	"cmp":                    true,
	"container/list":         true,
	"context":                true,
	"crypto/rand":            true,
	"crypto/sha256":          true,
	"crypto/sha512":          true,
	"database/sql":           true,
	"database/sql/driver":    true,
	"encoding/base64":        true,
	"encoding/hex":           true,
	"encoding/json":          true,
	"errors":                 true,
	"fmt":                    true,
	"hash":                   true,
	"io":                     true,
	"iter":                   true,
	"log":                    true,
	"log/slog":               true,
	"maps":                   true,
	"math":                   true,
	"math/bits":              true,
	"path":                   true,
	"path/filepath":          true,
	"reflect":                true,
	"regexp":                 true,
	"runtime":                true,
	"slices":                 true,
	"sort":                   true,
	"strconv":                true,
	"strings":                true,
	"sync":                   true,
	"sync/atomic":            true,
	"time":                   true,
	"unicode":                true,
	"unicode/utf8":           true,
	"github.com/google/uuid": true,
	"gopkg.in/yaml.v3":       true,
	// io/fs only reads, and semver only computes.
	"io/fs":                            true,
	"github.com/Masterminds/semver/v3": true,
}

// pureExternalOps lists operations of effectful stdlib packages that change
// nothing (such as net/http.StatusText or os.Stat).
var pureExternalOps = map[effectOpKey]bool{
	{pkg: "net/http", name: "StatusText"}:            true,
	{pkg: "net/http", name: "NewRequest"}:            true,
	{pkg: "net/http", name: "NewRequestWithContext"}: true,
	{pkg: "net/http", name: "CanonicalHeaderKey"}:    true,
	{pkg: "os", name: "Getenv"}:                      true,
	{pkg: "os", name: "LookupEnv"}:                   true,
	{pkg: "os", name: "IsNotExist"}:                  true,
	{pkg: "os", name: "IsExist"}:                     true,
	{pkg: "os", name: "IsPermission"}:                true,
	{pkg: "os", name: "IsTimeout"}:                   true,
	{pkg: "os", name: "Lstat"}:                       true,
	{pkg: "os", name: "ReadFile"}:                    true,
	{pkg: "os", name: "Readlink"}:                    true,
	{pkg: "os", name: "SameFile"}:                    true,
	{pkg: "os", name: "Stat"}:                        true,
	{pkg: "syscall", recv: "Timespec", name: "Unix"}: true,

	{pkg: "modernc.org/sqlite", recv: "Error", name: "Code"}: true,
}

// isSealedPureInterface reports an interface of a pure package with an unexported
// method, such as reflect.Type: another package implements it only by embedding it.
func isSealedPureInterface(fn *types.Func, iface *types.Interface) bool {
	if fn.Pkg() == nil || !pureExternalPackages[fn.Pkg().Path()] {
		return false
	}
	for method := range iface.Methods() {
		if !method.Exported() && method.Pkg() == fn.Pkg() {
			return true
		}
	}
	return false
}

// safeStdlibInterfaces lists stdlib interfaces whose methods are pure/host-state
// safe without needing concrete in-module implementations.
func isSafeStdlibInterface(iface *types.Interface, methodName string) bool {
	if iface == nil {
		return false
	}
	// error.Error()
	if iface.NumMethods() == 1 && methodName == "Error" && iface.Method(0).Name() == "Error" {
		return true
	}
	// context.Context methods
	if methodName == "Done" || methodName == "Err" || methodName == "Deadline" || methodName == "Value" {
		for i := range iface.NumMethods() {
			if iface.Method(i).Pkg() != nil && iface.Method(i).Pkg().Path() == "context" {
				return true
			}
		}
		if iface.NumMethods() == 4 {
			return true
		}
	}
	// fmt.Stringer
	if iface.NumMethods() == 1 && methodName == "String" && iface.Method(0).Name() == "String" {
		return true
	}
	// database/sql.Result (LastInsertId, RowsAffected)
	if iface.NumMethods() == 2 && (methodName == "LastInsertId" || methodName == "RowsAffected") {
		return true
	}
	return false
}

type callableTarget struct {
	fn     *types.Func
	lit    *ast.FuncLit
	litPkg *invariants.TypedPackage
	// env holds what lit captured where it was stored in a field. It is nil for a
	// literal that the walk itself came across.
	env      map[*types.Var][]callableTarget
	unproved bool
}

type callableKey struct {
	fn       *types.Func
	lit      *ast.FuncLit
	env      uintptr
	unproved bool
}

func (t callableTarget) key() callableKey {
	key := callableKey{fn: t.fn, lit: t.lit, unproved: t.unproved}
	if len(t.env) > 0 {
		key.env = reflect.ValueOf(t.env).Pointer()
	}
	return key
}

// callableSet holds the functions that one variable may stand for.
type callableSet struct {
	targets []callableTarget
	known   map[callableKey]bool
}

type implementationKey struct {
	iface  *types.Interface
	method string
}

// effectIndex holds what every service check looks up in the same program.
type effectIndex struct {
	prog            *invariants.Program
	funcDecls       map[*types.Func]funcDeclInfo
	namedTypes      []*types.Named
	externalTypes   []*types.Named
	variables       map[*types.Var][]callableTarget
	fieldTargets    map[*types.Var][]callableTarget
	implementations map[implementationKey][]*types.Func
}

func newEffectIndex(prog *invariants.Program) *effectIndex {
	variables := indexLocalFuncs(prog)
	return &effectIndex{
		prog: prog, funcDecls: indexFuncDecls(prog), namedTypes: indexNamedTypes(prog), externalTypes: indexExternalTypes(prog),
		variables: variables, fieldTargets: indexFieldFuncTargets(prog, variables), implementations: map[implementationKey][]*types.Func{},
	}
}

func (x *effectIndex) implementing(iface *types.Interface, method string) []*types.Func {
	key := implementationKey{iface: iface, method: method}
	found, ok := x.implementations[key]
	if !ok {
		found = concreteImplementations(x.namedTypes, iface, method)
		x.implementations[key] = found
	}
	return found
}

// CheckServiceEffectClass verifies that the type-checked call graph rooted at
// service reaches no side-effect sink outside effect, tracing through direct
// calls, callbacks, function-typed struct fields, interface dispatch, process
// launches, and external packages, and rejecting unproved dispatch.
func CheckServiceEffectClass(
	r *invariants.Run,
	prog *invariants.Program,
	relName string,
	service string,
	effect recordrelations.EffectClass,
) {
	newEffectIndex(prog).check(r, relName, service, effect)
}

func (x *effectIndex) check(r *invariants.Run, relName, service string, effect recordrelations.EffectClass) {
	root, ok := resolveQualifiedFunc(x.prog, service)
	if !ok {
		site := snib.InputSite{File: recordRelationCatalog, Key: relName + ":" + service}
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "record relation %s declares write service %q, which was not found in the type-checked program", relName, service)
		return
	}
	w := &effectWalk{
		index: x, module: r.Go().Module, sinks: effectSinkTable(r.Go().Module),
		effect: effect, bound: map[*types.Var]*callableSet{}, returning: map[returnedKey]bool{},
	}
	for _, found := range w.findings(root) {
		r.ReportAt(found.pos, invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + found.chain}, "record write service %s (relation %s, effect %s) %s via %s",
			service, relName, effect, found.reaches, found.chain)
	}
}

type effectFinding struct {
	pos            token.Pos
	reaches, chain string
}

// effectWalk follows everything that one service reaches. Whoever passes a
// callback is reached from the same service, so the functions that a variable may
// stand for are one set, whichever call gave them.
type effectWalk struct {
	index  *effectIndex
	module string
	sinks  map[effectOpKey]recordrelations.EffectClass
	effect recordrelations.EffectClass

	bound map[*types.Var]*callableSet
	// returning holds the functions whose results are being resolved.
	returning map[returnedKey]bool
	// strict treats a variable that nothing was bound to as unproved. Before all
	// bindings are known it only means that they were not come across yet.
	strict  bool
	grew    bool
	visited map[callableKey]bool
	found   []effectFinding
	placed  map[token.Pos]bool
}

// findings walks from root until the bindings stop growing. They only grow, and
// the program has finitely many variables and functions.
func (w *effectWalk) findings(root *types.Func) []effectFinding {
	for _, strict := range []bool{false, true} {
		w.strict, w.grew = strict, true
		for w.grew {
			w.grew, w.found = false, nil
			w.visited, w.placed = map[callableKey]bool{}, map[token.Pos]bool{}
			w.walkFunc(root, []string{formatFunc(root)})
		}
	}
	return w.found
}

// report keeps the first way to a place.
func (w *effectWalk) report(pos token.Pos, chain []string, format string, args ...any) {
	if w.placed[pos] {
		return
	}
	w.placed[pos] = true
	w.found = append(w.found, effectFinding{pos: pos, reaches: fmt.Sprintf(format, args...), chain: strings.Join(chain, " -> ")})
}

// bind adds targets to what v may stand for. Without targets v is bound to none,
// as a parameter that is given nil.
func (w *effectWalk) bind(v *types.Var, targets []callableTarget) {
	set := w.bound[v]
	if set == nil {
		set = &callableSet{known: map[callableKey]bool{}}
		w.bound[v], w.grew = set, true
	}
	for _, target := range targets {
		if key := target.key(); !set.known[key] {
			set.known[key], w.grew = true, true
			set.targets = append(set.targets, target)
		}
	}
}

func (w *effectWalk) lookup(v *types.Var, env map[*types.Var][]callableTarget) ([]callableTarget, bool) {
	if targets, ok := env[v]; ok {
		return targets, true
	}
	if set := w.bound[v]; set != nil {
		return set.targets, true
	}
	// No single service sees every assignment of a package variable.
	if v.Pkg() != nil && v.Parent() == v.Pkg().Scope() && len(w.index.variables[v]) > 0 {
		return w.index.variables[v], true
	}
	return nil, false
}

func (w *effectWalk) resolve(pkg *invariants.TypedPackage, expr ast.Expr, env map[*types.Var][]callableTarget) []callableTarget {
	switch e := unwrapExpr(expr).(type) {
	case *ast.Ident:
		switch obj := pkg.Info.ObjectOf(e).(type) {
		case *types.Func:
			return []callableTarget{{fn: obj}}
		case *types.Var:
			if targets, ok := w.lookup(obj, env); ok || !w.strict {
				return targets
			}
		case *types.Nil:
			return nil
		}
	case *ast.SelectorExpr:
		if sel, ok := pkg.Info.Selections[e]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return []callableTarget{{fn: fn}}
			}
			if field, ok := sel.Obj().(*types.Var); ok && len(w.index.fieldTargets[field]) > 0 {
				return w.index.fieldTargets[field]
			}
		} else if fn, ok := pkg.Info.Uses[e.Sel].(*types.Func); ok {
			return []callableTarget{{fn: fn}}
		}
	case *ast.FuncLit:
		return []callableTarget{{lit: e, litPkg: pkg, env: env}}
	case *ast.CallExpr:
		if targets, ok := w.returned(pkg, e, 0); ok {
			return targets
		}
	}
	return []callableTarget{{unproved: true}}
}

// returned resolves the functions that a call of a declared function gives back
// as its result at position at. What the callee captured is bound when the walk
// enters it, which it does because the call itself is walked.
func (w *effectWalk) returned(pkg *invariants.TypedPackage, call *ast.CallExpr, at int) ([]callableTarget, bool) {
	var callee *types.Func
	switch fun := unwrapExpr(call.Fun).(type) {
	case *ast.Ident:
		callee, _ = pkg.Info.Uses[fun].(*types.Func)
	case *ast.SelectorExpr:
		callee, _ = pkg.Info.Uses[fun.Sel].(*types.Func)
	}
	if callee == nil {
		return nil, false
	}
	callee = callee.Origin()
	decl := w.index.funcDecls[callee]
	if decl.body == nil {
		return nil, false
	}
	key := returnedKey{fn: callee, at: at}
	if w.returning[key] {
		return nil, true
	}
	w.returning[key] = true
	defer delete(w.returning, key)
	var out []callableTarget
	ast.Inspect(decl.body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			out = append(out, w.returnedBy(decl, node, at)...)
		}
		return true
	})
	return out, true
}

func (w *effectWalk) returnedBy(decl funcDeclInfo, ret *ast.ReturnStmt, at int) []callableTarget {
	switch {
	case len(ret.Results) == 0:
		i := 0
		for _, field := range decl.decl.Type.Results.List {
			for _, name := range field.Names {
				if i == at {
					return w.resolve(decl.pkg, name, nil)
				}
				i++
			}
		}
	case len(ret.Results) == 1 && at > 0:
		if call, ok := unwrapExpr(ret.Results[0]).(*ast.CallExpr); ok {
			if targets, ok := w.returned(decl.pkg, call, at); ok {
				return targets
			}
		}
	case at < len(ret.Results):
		return w.resolve(decl.pkg, ret.Results[at], nil)
	}
	return []callableTarget{{unproved: true}}
}

type returnedKey struct {
	fn *types.Func
	at int
}

// bindArgs binds the function-typed parameters of callee to what a call gives.
func (w *effectWalk) bindArgs(pkg *invariants.TypedPackage, callee *types.Func, args []ast.Expr, env map[*types.Var][]callableTarget) {
	decl := w.index.funcDecls[callee]
	if decl.decl == nil {
		return
	}
	i := 0
	for _, field := range decl.decl.Type.Params.List {
		if len(field.Names) == 0 {
			i++
		}
		for _, name := range field.Names {
			if param, ok := decl.pkg.Info.Defs[name].(*types.Var); ok && i < len(args) && isFuncVar(param) {
				w.bind(param, w.resolve(pkg, args[i], env))
			}
			i++
		}
	}
}

func isFuncVar(v *types.Var) bool {
	_, ok := v.Type().Underlying().(*types.Signature)
	return ok
}

// sink reports a call of a known effect, and whether callee is one.
func (w *effectWalk) sink(pos token.Pos, callee *types.Func, chain []string) bool {
	class, ok := lookupEffectSink(w.sinks, callee)
	if ok && class != w.effect {
		w.report(pos, chain, "reaches %s operation %s", class, formatFunc(callee))
	}
	return ok
}

func (w *effectWalk) callFunc(pkg *invariants.TypedPackage, call *ast.CallExpr, callee *types.Func, env map[*types.Var][]callableTarget, chain []string) {
	callee = callee.Origin()
	w.bindArgs(pkg, callee, call.Args, env)
	if w.sink(call.Pos(), callee, chain) || callee.Pkg() == nil {
		return
	}
	path := callee.Pkg().Path()
	if path == w.module || strings.HasPrefix(path, w.module+"/") {
		w.walkFunc(callee, slices.Concat(chain, []string{formatFunc(callee)}))
		return
	}
	// Another external package has to be proven free of effects first.
	if !pureExternalPackages[path] && !isPureExternalOp(callee) {
		w.report(call.Pos(), chain, "calls unproved external package function %s", formatFunc(callee))
	}
}

func (w *effectWalk) callTargets(pkg *invariants.TypedPackage, call *ast.CallExpr, what string, targets []callableTarget, env map[*types.Var][]callableTarget, chain []string) {
	for _, target := range targets {
		switch {
		case target.unproved:
			w.report(call.Pos(), chain, "invokes unproved %s", what)
		case target.fn != nil:
			w.callFunc(pkg, call, target.fn, env, chain)
		case target.lit != nil:
			w.walkLit(target, chain)
		}
	}
}

func (w *effectWalk) callInterface(pkg *invariants.TypedPackage, call *ast.CallExpr, method *types.Func, iface *types.Interface, env map[*types.Var][]callableTarget, chain []string) {
	if w.sink(call.Pos(), method, chain) || isSafeStdlibInterface(iface, method.Name()) {
		return
	}
	implementations := w.index.implementing(iface, method.Name())
	if len(implementations) == 0 && !isSealedPureInterface(method, iface) && !w.index.onlyPureTypesImplement(method, iface) {
		w.report(call.Pos(), chain, "invokes unproved interface method %s", formatFunc(method))
	}
	for _, implementation := range implementations {
		w.callFunc(pkg, call, implementation, env, chain)
	}
}

func (w *effectWalk) walkFunc(fn *types.Func, chain []string) {
	key := callableTarget{fn: fn}.key()
	decl := w.index.funcDecls[fn]
	if w.visited[key] || decl.body == nil {
		return
	}
	w.visited[key] = true
	w.walkBody(decl.pkg, decl.body, nil, chain)
}

func (w *effectWalk) walkLit(target callableTarget, chain []string) {
	if key := target.key(); !w.visited[key] {
		w.visited[key] = true
		w.walkBody(target.litPkg, target.lit.Body, target.env, chain)
	}
}

func (w *effectWalk) walkBody(pkg *invariants.TypedPackage, body *ast.BlockStmt, env map[*types.Var][]callableTarget, chain []string) {
	w.bindLocals(pkg, body, env)
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			w.walkLit(callableTarget{lit: node, litPkg: pkg, env: env}, chain)
			return false
		case *ast.CallExpr:
			if value, ok := pkg.Info.Types[node.Fun]; !ok || !value.IsType() {
				w.walkCall(pkg, node, env, chain)
			}
		}
		return true
	})
}

// bindLocals binds the function variables that body assigns. A literal inside it
// binds its own.
func (w *effectWalk) bindLocals(pkg *invariants.TypedPackage, body *ast.BlockStmt, env map[*types.Var][]callableTarget) {
	assign := func(name *ast.Ident, value ast.Expr) {
		if v, ok := pkg.Info.ObjectOf(name).(*types.Var); ok && isFuncVar(v) {
			w.bind(v, w.resolve(pkg, value, env))
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
				w.bindResults(pkg, s)
				return true
			}
			for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
				if name, ok := s.Lhs[i].(*ast.Ident); ok {
					assign(name, s.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			for i := 0; i < len(s.Names) && i < len(s.Values); i++ {
				assign(s.Names[i], s.Values[i])
			}
		}
		return true
	})
}

// bindResults binds the function variables among the results of one call.
func (w *effectWalk) bindResults(pkg *invariants.TypedPackage, s *ast.AssignStmt) {
	for i, lhs := range s.Lhs {
		name, ok := lhs.(*ast.Ident)
		if !ok {
			continue
		}
		v, ok := pkg.Info.ObjectOf(name).(*types.Var)
		if !ok || !isFuncVar(v) {
			continue
		}
		targets := []callableTarget{{unproved: true}}
		if call, ok := unwrapExpr(s.Rhs[0]).(*ast.CallExpr); ok {
			if found, ok := w.returned(pkg, call, i); ok {
				targets = found
			}
		}
		w.bind(v, targets)
	}
}

func (w *effectWalk) walkCall(pkg *invariants.TypedPackage, call *ast.CallExpr, env map[*types.Var][]callableTarget, chain []string) {
	switch fun := unwrapExpr(call.Fun).(type) {
	case *ast.FuncLit:
		w.walkLit(callableTarget{lit: fun, litPkg: pkg, env: env}, chain)
	case *ast.Ident:
		switch obj := pkg.Info.Uses[fun].(type) {
		case *types.Func:
			w.callFunc(pkg, call, obj, env, chain)
		case *types.Builtin:
			// Builtins carry no external effects.
		case *types.Var:
			if cancelsContext(obj) {
				return
			}
			targets, bound := w.lookup(obj, env)
			if !bound {
				targets = []callableTarget{{unproved: true}}
			}
			w.callTargets(pkg, call, "callback "+obj.Name(), targets, env, chain)
		default:
			w.report(call.Pos(), chain, "contains unproved call dispatch")
		}
	case *ast.SelectorExpr:
		w.walkSelectorCall(pkg, call, fun, env, chain)
	default:
		w.report(call.Pos(), chain, "contains unproved dynamic call dispatch")
	}
}

func (w *effectWalk) walkSelectorCall(pkg *invariants.TypedPackage, call *ast.CallExpr, fun *ast.SelectorExpr, env map[*types.Var][]callableTarget, chain []string) {
	sel, ok := pkg.Info.Selections[fun]
	if !ok {
		if fn, ok := pkg.Info.Uses[fun.Sel].(*types.Func); ok {
			w.callFunc(pkg, call, fn, env, chain)
			return
		}
		w.report(call.Pos(), chain, "contains unproved selector dispatch")
		return
	}
	switch obj := sel.Obj().(type) {
	case *types.Func:
		if iface, ok := sel.Recv().Underlying().(*types.Interface); ok {
			w.callInterface(pkg, call, obj, iface, env, chain)
			return
		}
		w.callFunc(pkg, call, obj, env, chain)
	case *types.Var:
		targets := w.index.fieldTargets[obj]
		if len(targets) == 0 {
			targets = []callableTarget{{unproved: true}}
		}
		w.callTargets(pkg, call, "function field "+obj.Name(), targets, env, chain)
	}
}
