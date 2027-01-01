package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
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
	prog := r.Types()
	checked := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			checked++
			CheckServiceEffectClass(r, prog, string(rel.Name)+"."+op.ID, op.Service, op.Effect)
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
}

// pureExternalOps lists operations of effectful stdlib packages that change
// nothing (such as net/http.StatusText or os.Stat).
var pureExternalOps = map[effectOpKey]bool{
	{pkg: "net/http", name: "StatusText"}:               true,
	{pkg: "net/http", name: "NewRequest"}:               true,
	{pkg: "net/http", name: "NewRequestWithContext"}:    true,
	{pkg: "net/http", name: "CanonicalHeaderKey"}:       true,
	{pkg: "io/fs", recv: "FileMode", name: "IsDir"}:     true,
	{pkg: "io/fs", recv: "FileMode", name: "IsRegular"}: true,
	{pkg: "io/fs", recv: "FileMode", name: "Type"}:      true,
	{pkg: "os", name: "Getenv"}:                         true,
	{pkg: "os", name: "LookupEnv"}:                      true,
	{pkg: "os", name: "IsNotExist"}:                     true,
	{pkg: "os", name: "IsExist"}:                        true,
	{pkg: "os", name: "IsPermission"}:                   true,
	{pkg: "os", name: "IsTimeout"}:                      true,
	{pkg: "os", name: "Lstat"}:                          true,
	{pkg: "os", name: "ReadFile"}:                       true,
	{pkg: "os", name: "Readlink"}:                       true,
	{pkg: "os", name: "SameFile"}:                       true,
	{pkg: "os", name: "Stat"}:                           true,
	{pkg: "syscall", recv: "Timespec", name: "Unix"}:    true,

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
	// env holds the callbacks that lit captured where it was written.
	env      map[*types.Var][]callableTarget
	unproved bool
}

// key names a function or literal together with every callback that it can reach
// through what it captured. A recursion that wraps its callback again on every
// call therefore has finitely many keys.
func (t callableTarget) key() string {
	captured := map[string]bool{}
	seen := map[string]bool{}
	var capture func(env map[*types.Var][]callableTarget)
	capture = func(env map[*types.Var][]callableTarget) {
		place := fmt.Sprintf("%p", env)
		if seen[place] {
			return
		}
		seen[place] = true
		for v, targets := range env {
			captured[fmt.Sprintf("%p", v)] = true
			for _, target := range targets {
				captured[fmt.Sprintf("%p=%s", v, target.name())] = true
				capture(target.env)
			}
		}
	}
	capture(t.env)
	return t.name() + "{" + strings.Join(slices.Sorted(maps.Keys(captured)), ";") + "}"
}

func (t callableTarget) name() string { return fmt.Sprintf("%p/%p/%t", t.fn, t.lit, t.unproved) }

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
	rootFn, ok := resolveQualifiedFunc(prog, service)
	if !ok {
		site := snib.InputSite{File: recordRelationCatalog, Key: relName + ":" + service}
		r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "record relation %s declares write service %q, which was not found in the type-checked program", relName, service)
		return
	}
	module := r.Go().Module
	sinks := effectSinkTable(module)
	funcDecls := indexFuncDecls(prog)
	namedTypes := indexNamedTypes(prog)
	fieldTargets := indexFieldFuncTargets(prog)

	visitedFn := map[string]bool{}
	visitedLit := map[*ast.FuncLit]bool{}
	activeLit := map[string]bool{}

	var walkBody func(pkg *invariants.TypedPackage, body *ast.BlockStmt, bindings map[*types.Var][]callableTarget, chain []string)
	var walkFunc func(fn *types.Func, bindings map[*types.Var][]callableTarget, chain []string)

	// walkLit follows a literal once, and again for each set of callbacks that it
	// captured, but never inside itself.
	walkLit := func(pkg *invariants.TypedPackage, lit *ast.FuncLit, env map[*types.Var][]callableTarget, chain []string) {
		key := callableTarget{lit: lit, env: env}.key()
		if activeLit[key] || (visitedLit[lit] && len(env) == 0) {
			return
		}
		visitedLit[lit], activeLit[key] = true, true
		walkBody(pkg, lit.Body, env, chain)
		activeLit[key] = false
	}

	checkFuncRef := func(pos ast.Node, callee *types.Func, argBindings map[*types.Var][]callableTarget, chain []string) {
		if callee == nil {
			return
		}
		if sinkClass, isSink := lookupEffectSink(sinks, callee); isSink {
			if sinkClass != effect {
				r.ReportAt(pos.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s, effect %s) reaches %s operation %s via %s",
					service, relName, effect, sinkClass, formatFunc(callee), strings.Join(chain, " -> "))
			}
			return
		}
		if callee.Pkg() == nil {
			return
		}
		pkgPath := callee.Pkg().Path()
		if strings.HasPrefix(pkgPath, module+"/") || pkgPath == module {
			walkFunc(callee, argBindings, append(chain, formatFunc(callee)))
			return
		}
		// External package: must be in the closed pure/host-state-safe allowlist
		// or pureExternalOps; otherwise fail closed as unproved external effect.
		if pureExternalPackages[pkgPath] || isPureExternalOp(callee) {
			return
		}
		r.ReportAt(pos.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s, effect %s) calls unproved external package function %s via %s",
			service, relName, effect, formatFunc(callee), strings.Join(chain, " -> "))
	}

	resolveExprTargets := func(pkg *invariants.TypedPackage, expr ast.Expr, bindings map[*types.Var][]callableTarget) []callableTarget {
		switch e := unwrapExpr(expr).(type) {
		case *ast.Ident:
			switch obj := pkg.Info.Uses[e].(type) {
			case *types.Func:
				return []callableTarget{{fn: obj}}
			case *types.Var:
				if t, ok := bindings[obj]; ok {
					return t
				}
				return []callableTarget{{unproved: true}}
			case *types.Nil:
				return nil
			}
		case *ast.SelectorExpr:
			if sel, ok := pkg.Info.Selections[e]; ok {
				if fn, ok := sel.Obj().(*types.Func); ok {
					return []callableTarget{{fn: fn}}
				}
				if fv, ok := sel.Obj().(*types.Var); ok {
					if t, ok := fieldTargets[fv]; ok && len(t) > 0 {
						return t
					}
					return []callableTarget{{unproved: true}}
				}
			}
			if fn, ok := pkg.Info.Uses[e.Sel].(*types.Func); ok {
				return []callableTarget{{fn: fn}}
			}
		case *ast.FuncLit:
			return []callableTarget{{lit: e, litPkg: pkg, env: bindings}}
		}
		return []callableTarget{{unproved: true}}
	}

	bindCallArgs := func(pkg *invariants.TypedPackage, callee *types.Func, args []ast.Expr, callerBindings map[*types.Var][]callableTarget) map[*types.Var][]callableTarget {
		decl, ok := funcDecls[callee]
		if !ok || decl.decl == nil || decl.decl.Type == nil || decl.decl.Type.Params == nil {
			return nil
		}
		var params []*types.Var
		for _, field := range decl.decl.Type.Params.List {
			if len(field.Names) == 0 {
				params = append(params, nil)
				continue
			}
			for _, name := range field.Names {
				if v, ok := decl.pkg.Info.Defs[name].(*types.Var); ok {
					params = append(params, v)
				} else {
					params = append(params, nil)
				}
			}
		}
		out := map[*types.Var][]callableTarget{}
		for i, param := range params {
			if param == nil || i >= len(args) {
				continue
			}
			if _, isSig := param.Type().Underlying().(*types.Signature); !isSig {
				continue
			}
			out[param] = resolveExprTargets(pkg, args[i], callerBindings)
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}

	walkFunc = func(fn *types.Func, bindings map[*types.Var][]callableTarget, chain []string) {
		if fn == nil {
			return
		}
		// A function is followed again for each new set of callbacks.
		key := callableTarget{fn: fn, env: bindings}.key()
		if visitedFn[key] {
			return
		}
		visitedFn[key] = true
		decl, hasBody := funcDecls[fn]
		if !hasBody || decl.body == nil {
			return
		}
		walkBody(decl.pkg, decl.body, bindings, chain)
	}

	walkBody = func(pkg *invariants.TypedPackage, body *ast.BlockStmt, bindings map[*types.Var][]callableTarget, chain []string) {
		localBindings := make(map[*types.Var][]callableTarget, len(bindings))
		for k, v := range bindings {
			localBindings[k] = append([]callableTarget(nil), v...)
		}
		// Collect local function-variable assignments before inspecting calls.
		ast.Inspect(body, func(n ast.Node) bool {
			if _, isLit := n.(*ast.FuncLit); isLit {
				return false
			}
			switch s := n.(type) {
			case *ast.AssignStmt:
				for i := 0; i < len(s.Lhs) && i < len(s.Rhs); i++ {
					id, ok := s.Lhs[i].(*ast.Ident)
					if !ok {
						continue
					}
					v, ok := pkg.Info.Defs[id].(*types.Var)
					if !ok {
						v, ok = pkg.Info.Uses[id].(*types.Var)
					}
					if !ok || v == nil {
						continue
					}
					if _, isSig := v.Type().Underlying().(*types.Signature); isSig {
						localBindings[v] = append(localBindings[v], resolveExprTargets(pkg, s.Rhs[i], localBindings)...)
					}
				}
			case *ast.ValueSpec:
				for i := 0; i < len(s.Names) && i < len(s.Values); i++ {
					v, ok := pkg.Info.Defs[s.Names[i]].(*types.Var)
					if !ok || v == nil {
						continue
					}
					if _, isSig := v.Type().Underlying().(*types.Signature); isSig {
						localBindings[v] = append(localBindings[v], resolveExprTargets(pkg, s.Values[i], localBindings)...)
					}
				}
			}
			return true
		})

		ast.Inspect(body, func(n ast.Node) bool {
			if lit, isLit := n.(*ast.FuncLit); isLit {
				walkLit(pkg, lit, localBindings, chain)
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if tv, ok := pkg.Info.Types[call.Fun]; ok && tv.IsType() {
				return true
			}
			switch fun := unwrapExpr(call.Fun).(type) {
			case *ast.FuncLit:
				walkLit(pkg, fun, localBindings, chain)
			case *ast.Ident:
				switch obj := pkg.Info.Uses[fun].(type) {
				case *types.Func:
					argBindings := bindCallArgs(pkg, obj, call.Args, localBindings)
					checkFuncRef(call, obj, argBindings, chain)
				case *types.Builtin:
					// Builtins carry no external effects.
				case *types.Var:
					if cancelsContext(obj) {
						return true
					}
					targets, bound := localBindings[obj]
					if !bound {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) invokes unproved callback %s via %s",
							service, relName, obj.Name(), strings.Join(chain, " -> "))
						return true
					}
					for _, t := range targets {
						if t.unproved {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) invokes unproved callback %s via %s",
								service, relName, obj.Name(), strings.Join(chain, " -> "))
							continue
						}
						if t.fn != nil {
							argBindings := bindCallArgs(pkg, t.fn, call.Args, localBindings)
							checkFuncRef(call, t.fn, argBindings, chain)
						} else if t.lit != nil {
							walkLit(t.litPkg, t.lit, t.env, chain)
						}
					}
				default:
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) contains unproved call dispatch via %s",
						service, relName, strings.Join(chain, " -> "))
				}
			case *ast.SelectorExpr:
				if sel, ok := pkg.Info.Selections[fun]; ok {
					if fn, ok := sel.Obj().(*types.Func); ok {
						if iface, isIface := sel.Recv().Underlying().(*types.Interface); isIface {
							if sinkClass, isSink := lookupEffectSink(sinks, fn); isSink {
								if sinkClass != effect {
									r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s, effect %s) reaches %s operation %s via %s",
										service, relName, effect, sinkClass, formatFunc(fn), strings.Join(chain, " -> "))
								}
								return true
							}
							if isSafeStdlibInterface(iface, fn.Name()) {
								return true
							}
							impls := concreteImplementations(namedTypes, iface, fn.Name())
							if len(impls) == 0 {
								if isSealedPureInterface(fn, iface) {
									return true
								}
								r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) invokes unproved interface method %s via %s",
									service, relName, formatFunc(fn), strings.Join(chain, " -> "))
								return true
							}
							for _, impl := range impls {
								argBindings := bindCallArgs(pkg, impl, call.Args, localBindings)
								checkFuncRef(call, impl, argBindings, chain)
							}
							return true
						}
						argBindings := bindCallArgs(pkg, fn, call.Args, localBindings)
						checkFuncRef(call, fn, argBindings, chain)
						return true
					}
					if fv, ok := sel.Obj().(*types.Var); ok {
						targets := fieldTargets[fv]
						if len(targets) == 0 {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) invokes unproved function field %s via %s",
								service, relName, fv.Name(), strings.Join(chain, " -> "))
							return true
						}
						for _, t := range targets {
							if t.unproved {
								r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) invokes unproved function field %s via %s",
									service, relName, fv.Name(), strings.Join(chain, " -> "))
								continue
							}
							if t.fn != nil {
								argBindings := bindCallArgs(pkg, t.fn, call.Args, localBindings)
								checkFuncRef(call, t.fn, argBindings, chain)
							} else if t.lit != nil {
								walkLit(t.litPkg, t.lit, t.env, chain)
							}
						}
						return true
					}
				}
				if fn, ok := pkg.Info.Uses[fun.Sel].(*types.Func); ok {
					argBindings := bindCallArgs(pkg, fn, call.Args, localBindings)
					checkFuncRef(call, fn, argBindings, chain)
					return true
				}
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) contains unproved selector dispatch via %s",
					service, relName, strings.Join(chain, " -> "))
			default:
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: relName + ":" + service + ":" + strings.Join(chain, " -> ")}, "record write service %s (relation %s) contains unproved dynamic call dispatch via %s",
					service, relName, strings.Join(chain, " -> "))
			}
			return true
		})
	}

	walkFunc(rootFn, nil, []string{formatFunc(rootFn)})
}
