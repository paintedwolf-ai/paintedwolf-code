package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// portablePython holds the PY14 systemic structural invariants for Portable
// Python: guest-triggered HTTP must cross the mediated bridge, and guest
// workspace mounts must select the mediated editor/worker filesystem across
// both wazero and native-aot backends.
var portablePython = []invariants.Invariant{
	{
		// Guest-triggered HTTP must cross the product's mediated HTTP bridge.
		// Production entry points:
		//   - internal/portablepython.(*Service).ExecuteTool
		//   - internal/portablepython.(*GuestHTTPBridgeFS).OpenFile
		//   - internal/portablepython.(*httpBridgeFile).Read / Seek
		//   - internal/pythonhttp.(*GuestHTTPAdapter).HandleJSON / ReadStreamChunk
		// Approved door (traversal stops here):
		//   - internal/httpaction.Perform
		// Staging artifact fetch (pythonruntime.FetchEngineArtifact, image_stage)
		// is unreachable from guest dispatch and therefore passes cleanly.
		Name:  "portable-python-guest-http-uses-mediated-bridge",
		Claim: "Guest-triggered HTTP must cross the product's mediated HTTP bridge.",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/portablepython", "Service.ExecuteTool"),
			invariants.Func("internal/portablepython", "NewGuestHTTPBridgeFS"),
			invariants.Func("internal/pythonhttp", "GuestHTTPAdapter.HandleJSON"),
			invariants.Func("internal/httpaction", "Perform"),
		},
		Check: checkPortablePythonGuestHTTP,
	},
	{
		// Guest workspace mounts must select the mediated editor/worker
		// filesystem across both wazero and native-aot registration paths.
		// Raw host-directory mount constructors:
		//   - wazero.FSConfig.WithDirMount / WithReadOnlyDirMount
		//   - internal/pythonruntime.newHostDirSysFS / hostDirSysFS{}
		// Only explicit trusted image/private scratch mount roles are allowed:
		//   - "/usr/local/lib" (read-only stdlib)
		//   - DefaultGuestPackagesMount ("/packages", read-only bundled packages)
		//   - DefaultGuestScratchMount ("/tmp", private per-invocation scratch)
		Name:  "portable-python-workspace-mounts-use-mediated-fs",
		Claim: "Guest workspace mounts must select the mediated editor/worker filesystem across both wazero and native-aot registration paths.",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/pythonruntime", "NewWorkspaceSysFS"),
			invariants.Func("internal/pythonruntime", "WazeroRuntime.buildModuleConfig"),
			invariants.Func("internal/pythonruntime", "NativeEngineRuntime.buildPreopens"),
			invariants.Func("internal/pythonruntime", "newHostDirSysFS"),
		},
		Check: checkPortablePythonWorkspaceMounts,
	},
}

type typedFuncBody struct {
	pkg  *invariants.TypedPackage
	file *invariants.GoFile
	decl *ast.FuncDecl
	fn   *types.Func
}

func indexTypedFuncBodies(prog *invariants.Program) map[invariants.Identity]typedFuncBody {
	index := make(map[invariants.Identity]typedFuncBody)
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for i, syntax := range pkg.Syntax() {
			f := pkg.Files[i]
			for _, decl := range syntax.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				if obj, ok := pkg.Info.Defs[fn.Name].(*types.Func); ok && obj != nil {
					if id, _, ok := invariants.IdentityOf(obj); ok {
						index[id] = typedFuncBody{pkg: pkg, file: f, decl: fn, fn: obj}
					}
				}
			}
		}
	}
	return index
}

func isApprovedGuestHTTPDoor(modulePath string, id invariants.Identity) bool {
	return id.Is(modulePath+"/internal/httpaction", "Perform")
}

func rawGuestHTTPBypassReason(id invariants.Identity) string {
	switch id.Pkg {
	case "net/http":
		switch {
		case id.Recv == "" && (id.Name == "Get" || id.Name == "Post" || id.Name == "PostForm" || id.Name == "Head"):
			return "calls net/http." + id.Name + " bypassing httpaction.Perform"
		case id.Recv == "Client" && (id.Name == "Do" || id.Name == "Get" || id.Name == "Post" || id.Name == "PostForm" || id.Name == "Head"):
			return "calls (*net/http.Client)." + id.Name + " bypassing httpaction.Perform"
		case (id.Recv == "Transport" || id.Recv == "RoundTripper") && id.Name == "RoundTrip":
			return "calls net/http." + id.Recv + ".RoundTrip bypassing httpaction.Perform"
		}
	case "net":
		switch {
		case id.Recv == "" && (id.Name == "Dial" || id.Name == "DialTimeout" || id.Name == "DialIP" || id.Name == "DialTCP" || id.Name == "DialUDP" || id.Name == "DialUnix"):
			return "calls net." + id.Name + " bypassing httpaction.Perform"
		case id.Recv == "Dialer" && (id.Name == "Dial" || id.Name == "DialContext"):
			return "calls (*net.Dialer)." + id.Name + " bypassing httpaction.Perform"
		}
	case "crypto/tls":
		switch {
		case id.Recv == "" && (id.Name == "Dial" || id.Name == "DialWithDialer"):
			return "calls crypto/tls." + id.Name + " bypassing httpaction.Perform"
		case id.Recv == "Dialer" && (id.Name == "Dial" || id.Name == "DialContext"):
			return "calls (*crypto/tls.Dialer)." + id.Name + " bypassing httpaction.Perform"
		}
	}
	return ""
}

func namedTypeFromResult(fn *types.Func) *types.Named {
	if fn == nil {
		return nil
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Results() == nil || sig.Results().Len() == 0 {
		return nil
	}
	t := sig.Results().At(0).Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, _ := t.(*types.Named)
	return named
}

// collectReturnedNamedTypes walks a function body and returns every concrete
// *types.Named returned (directly or via pointer/composite literal) by return
// statements, so interface-typed methods like OpenFile(...) (sys.File, Errno)
// still resolve to their concrete bridge file types.
func collectReturnedNamedTypes(body typedFuncBody) []*types.Named {
	seen := make(map[*types.Named]bool)
	var out []*types.Named
	if body.decl == nil || body.decl.Body == nil || body.pkg == nil || body.pkg.Info == nil {
		return nil
	}
	ast.Inspect(body.decl.Body, func(n ast.Node) bool {
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		for _, res := range ret.Results {
			tv, ok := body.pkg.Info.Types[res]
			if !ok || tv.Type == nil {
				continue
			}
			t := tv.Type
			if ptr, ok := t.(*types.Pointer); ok {
				t = ptr.Elem()
			}
			if named, ok := t.(*types.Named); ok && named != nil && !seen[named] {
				seen[named] = true
				out = append(out, named)
			}
		}
		return true
	})
	return out
}

func collectTypeMethods(named *types.Named, bodies map[invariants.Identity]typedFuncBody) []invariants.Identity {
	if named == nil {
		return nil
	}
	var out []invariants.Identity
	for i := range named.NumMethods() {
		m := named.Method(i)
		if id, _, ok := invariants.IdentityOf(m); ok {
			if _, hasBody := bodies[id]; hasBody {
				out = append(out, id)
			}
		}
	}
	return out
}

// discoverGuestHTTPRoots derives the HTTP traversal roots from the registered
// direct-tool entry point, the registered WASI HTTP bridge constructor and all
// methods of its FS/File implementations, and the GuestHTTPAdapter methods.
// It fails closed (reporting a violation) if ANY expected live root disappears
// so coverage can never silently shrink.
func discoverGuestHTTPRoots(r *invariants.Run, modulePath string, bodies map[invariants.Identity]typedFuncBody) []invariants.Identity {
	ppPkg := modulePath + "/internal/portablepython"
	admPkg := modulePath + "/internal/pythonhttp"

	seen := make(map[invariants.Identity]bool)
	var roots []invariants.Identity
	addRoot := func(id invariants.Identity) {
		if id != (invariants.Identity{}) && !seen[id] {
			seen[id] = true
			roots = append(roots, id)
		}
	}

	// 1. Direct-tool Python dispatch entry.
	execTool := invariants.Identity{Pkg: ppPkg, Recv: "Service", Name: "ExecuteTool"}
	if _, ok := bodies[execTool]; !ok {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "missing required guest HTTP traversal root %s.(*Service).ExecuteTool", ppPkg)
	} else {
		addRoot(execTool)
	}

	// 2. Registered WASI HTTP bridge FS constructor -> all methods of bridge FS
	//    and all methods of concrete file types returned by OpenFile.
	bridgeCtor := invariants.Identity{Pkg: ppPkg, Name: "NewGuestHTTPBridgeFS"}
	bridgeBody, hasBridgeCtor := bodies[bridgeCtor]
	bridgeType := namedTypeFromResult(bridgeBody.fn)
	if !hasBridgeCtor || bridgeType == nil {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "missing required HTTP bridge constructor %s.NewGuestHTTPBridgeFS", ppPkg)
	} else {
		var openFileFn invariants.Identity
		for _, m := range collectTypeMethods(bridgeType, bodies) {
			addRoot(m)
			if m.Name == "OpenFile" {
				openFileFn = m
			}
		}
		if openFileFn == (invariants.Identity{}) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "registered HTTP bridge %s missing OpenFile method", bridgeType.Obj().Name())
		} else {
			fileTypes := collectReturnedNamedTypes(bodies[openFileFn])
			hasRead, hasSeek := false, false
			for _, ft := range fileTypes {
				for _, m := range collectTypeMethods(ft, bodies) {
					addRoot(m)
					if m.Name == "Read" {
						hasRead = true
					}
					if m.Name == "Seek" {
						hasSeek = true
					}
				}
			}
			if !hasRead || !hasSeek {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "registered HTTP bridge file returned by %s.OpenFile missing required Read/Seek methods (read=%v seek=%v)", bridgeType.Obj().Name(), hasRead, hasSeek)
			}
		}
	}

	// 3. Registered GuestHTTPAdapter methods.
	handleJSON := invariants.Identity{Pkg: admPkg, Recv: "GuestHTTPAdapter", Name: "HandleJSON"}
	readChunk := invariants.Identity{Pkg: admPkg, Recv: "GuestHTTPAdapter", Name: "ReadStreamChunk"}
	if _, ok := bodies[handleJSON]; !ok {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "missing required guest HTTP adapter root %s.(*GuestHTTPAdapter).HandleJSON", admPkg)
	} else {
		addRoot(handleJSON)
	}
	if _, ok := bodies[readChunk]; !ok {
		r.Report(invariants.ID{Call: "check", Finding: "violation"}, "missing required guest HTTP adapter root %s.(*GuestHTTPAdapter).ReadStreamChunk", admPkg)
	} else {
		addRoot(readChunk)
	}

	return roots
}

func checkPortablePythonGuestHTTP(r *invariants.Run) {
	prog := r.Types()
	modulePath := r.Go().Module
	bodies := indexTypedFuncBodies(prog)

	roots := discoverGuestHTTPRoots(r, modulePath, bodies)
	queue := append([]invariants.Identity(nil), roots...)
	visited := make(map[invariants.Identity]bool, len(roots))
	for _, id := range roots {
		visited[id] = true
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		body, ok := bodies[cur]
		if !ok {
			continue
		}
		ast.Inspect(body.decl.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				res := r.ResolveCall(body.file, node)
				if !res.IsResolved() {
					// Check calls through function-typed variables/fields resolving to net/http or net.
					if reason := checkIndirectRawHTTPCall(body.pkg, node); reason != "" {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(node.Pos())}, "%s: %s", body.fn.FullName(), reason)
					}
					return true
				}
				callee := res.Object
				if isApprovedGuestHTTPDoor(modulePath, callee) {
					// Stop traversal at the actual approved door.
					return true
				}
				if reason := rawGuestHTTPBypassReason(callee); reason != "" {
					r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(node.Pos())}, "%s: %s", body.fn.FullName(), reason)
					return true
				}
				if _, hasBody := bodies[callee]; hasBody && !visited[callee] {
					visited[callee] = true
					queue = append(queue, callee)
				}
			case *ast.SelectorExpr:
				if res := r.ResolveSelector(body.file, node); res.IsResolved() && res.Object.Recv == "" &&
					res.Object.Pkg == "net/http" && (res.Object.Name == "DefaultClient" || res.Object.Name == "DefaultTransport") {
					r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(node.Pos())}, "%s: references net/http.%s bypassing httpaction.Perform", body.fn.FullName(), res.Object.Name)
				}
			}
			return true
		})
	}
}

func checkIndirectRawHTTPCall(pkg *invariants.TypedPackage, call *ast.CallExpr) string {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	tv, ok := pkg.Info.Types[sel.X]
	if !ok || tv.Type == nil {
		return ""
	}
	t := tv.Type
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return ""
	}
	pkgPath := named.Obj().Pkg().Path()
	typeName := named.Obj().Name()
	if pkgPath == "net/http" && (typeName == "RoundTripper" || typeName == "Transport") && sel.Sel.Name == "RoundTrip" {
		return "calls net/http." + typeName + ".RoundTrip bypassing httpaction.Perform"
	}
	return ""
}

// trustedRawMountRoles lists the exact guest mount paths that are permitted
// to use raw host-directory mounts (immutable stdlib, immutable bundled
// packages, and per-invocation private scratch).
var trustedRawMountRoles = map[string]bool{
	"/usr/local/lib": true,
	"/packages":      true,
	"/tmp":           true,
}

func resolveConstantGuestPath(pkg *invariants.TypedPackage, expr ast.Expr) (string, bool) {
	if expr == nil || pkg == nil || pkg.Info == nil {
		return "", false
	}
	if tv, ok := pkg.Info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value), true
	}
	return "", false
}

func isRawHostDirType(modulePath string, t types.Type) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == modulePath+"/internal/pythonruntime" && named.Obj().Name() == "hostDirSysFS"
}

func isNewHostDirSysFS(modulePath string, id invariants.Identity) bool {
	return id.Is(modulePath+"/internal/pythonruntime", "newHostDirSysFS")
}

func isNativePreopenType(modulePath string, t types.Type) bool {
	if t == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == modulePath+"/internal/pythonruntime" && named.Obj().Name() == "nativePreopen"
}

// rawHostDirProducers returns every production function that directly or
// transitively constructs a raw hostDirSysFS (even if its return type is an
// interface like experimentalsys.FS).
func rawHostDirProducers(r *invariants.Run, modulePath string, bodies map[invariants.Identity]typedFuncBody) map[invariants.Identity]bool {
	producers := make(map[invariants.Identity]bool)
	callers := make(map[invariants.Identity][]invariants.Identity)

	for id, body := range bodies {
		if isNewHostDirSysFS(modulePath, id) {
			producers[id] = true
			continue
		}
		ast.Inspect(body.decl.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				res := r.ResolveCall(body.file, node)
				if !res.IsResolved() {
					return true
				}
				callee := res.Object
				if isNewHostDirSysFS(modulePath, callee) {
					// Only mark id as a producer if it returns a value (e.g. a helper
					// returning experimentalsys.FS or *hostDirSysFS), not a preopen
					// builder that binds trusted roles directly.
					if returnsFSOrHostDir(modulePath, body.fn) {
						producers[id] = true
					}
					return true
				}
				if calleeBody, ok := bodies[callee]; ok && returnsFSOrHostDir(modulePath, body.fn) && returnsFSOrHostDir(modulePath, calleeBody.fn) {
					callers[callee] = append(callers[callee], id)
				}
			case *ast.CompositeLit:
				if tv, ok := body.pkg.Info.Types[node]; ok && isRawHostDirType(modulePath, tv.Type) {
					if returnsFSOrHostDir(modulePath, body.fn) {
						producers[id] = true
					}
				}
			}
			return true
		})
	}

	// Fixed-point propagate through helper chains.
	var queue []invariants.Identity
	for id := range producers {
		queue = append(queue, id)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, caller := range callers[cur] {
			if !producers[caller] {
				producers[caller] = true
				queue = append(queue, caller)
			}
		}
	}
	return producers
}

func returnsFSOrHostDir(modulePath string, fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Results() == nil || sig.Results().Len() == 0 {
		return false
	}
	for i := range sig.Results().Len() {
		rt := sig.Results().At(i).Type()
		if isRawHostDirType(modulePath, rt) {
			return true
		}
		if named, ok := rt.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
			if named.Obj().Pkg().Path() == "github.com/tetratelabs/wazero/experimental/sys" && named.Obj().Name() == "FS" {
				return true
			}
		}
	}
	return false
}

func exprIsRawHostDir(r *invariants.Run, modulePath string, pkg *invariants.TypedPackage, f *invariants.GoFile, expr ast.Expr, producers map[invariants.Identity]bool, rawVars map[types.Object]bool) bool {
	if expr == nil {
		return false
	}
	expr = ast.Unparen(expr)
	if tv, ok := pkg.Info.Types[expr]; ok && isRawHostDirType(modulePath, tv.Type) {
		return true
	}
	switch e := expr.(type) {
	case *ast.CallExpr:
		if res := r.ResolveCall(f, e); res.IsResolved() && producers[res.Object] {
			return true
		}
	case *ast.Ident:
		if obj := pkg.Info.Uses[e]; obj != nil && rawVars[obj] {
			return true
		}
	}
	return false
}

func collectRawHostDirVars(r *invariants.Run, modulePath string, pkg *invariants.TypedPackage, f *invariants.GoFile, body *ast.BlockStmt, producers map[invariants.Identity]bool) map[types.Object]bool {
	rawVars := make(map[types.Object]bool)
	if body == nil {
		return rawVars
	}
	// Fixed-point over local assignments in the function body.
	changed := true
	for changed {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			assign, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i := 0; i < len(assign.Lhs) && i < len(assign.Rhs); i++ {
				id, ok := assign.Lhs[i].(*ast.Ident)
				if !ok {
					continue
				}
				if !exprIsRawHostDir(r, modulePath, pkg, f, assign.Rhs[i], producers, rawVars) {
					continue
				}
				obj := pkg.Info.Defs[id]
				if obj == nil {
					obj = pkg.Info.Uses[id]
				}
				if obj != nil && !rawVars[obj] {
					rawVars[obj] = true
					changed = true
				}
			}
			return true
		})
	}
	return rawVars
}

func checkPortablePythonWorkspaceMounts(r *invariants.Run) {
	prog := r.Types()
	modulePath := r.Go().Module
	bodies := indexTypedFuncBodies(prog)
	producers := rawHostDirProducers(r, modulePath, bodies)

	pkgs := r.TypedPackages("internal/pythonruntime", "internal/portablepython")
	for _, pkg := range pkgs {
		for i, syntax := range pkg.Syntax() {
			f := pkg.Files[i]
			for _, decl := range syntax.Decls {
				fnDecl, ok := decl.(*ast.FuncDecl)
				if !ok || fnDecl.Body == nil {
					continue
				}
				curFn, _ := pkg.Info.Defs[fnDecl.Name].(*types.Func)
				rawVars := collectRawHostDirVars(r, modulePath, pkg, f, fnDecl.Body, producers)
				ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.CallExpr:
						checkMountCall(r, modulePath, pkg, f, curFn, node, producers, rawVars)
					case *ast.CompositeLit:
						checkPreopenComposite(r, modulePath, pkg, f, curFn, node, producers, rawVars)
					}
					return true
				})
			}
		}
	}
}

func checkMountCall(
	r *invariants.Run,
	modulePath string,
	pkg *invariants.TypedPackage,
	f *invariants.GoFile,
	curFn *types.Func,
	call *ast.CallExpr,
	producers map[invariants.Identity]bool,
	rawVars map[types.Object]bool,
) {
	res := r.ResolveCall(f, call)
	if !res.IsResolved() {
		return
	}
	callee := res.Object

	// Wazero backend raw host-directory mount constructors:
	//   FSConfig.WithDirMount(dir, guestPath)
	//   FSConfig.WithReadOnlyDirMount(dir, guestPath)
	if callee.Pkg == "github.com/tetratelabs/wazero" && callee.Recv == "FSConfig" && (callee.Name == "WithDirMount" || callee.Name == "WithReadOnlyDirMount") {
		if len(call.Args) < 2 {
			return
		}
		guestPath, ok := resolveConstantGuestPath(pkg, call.Args[1])
		if !ok || !trustedRawMountRoles[guestPath] {
			r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s: wazero.%s mounts non-trusted guest path (only /usr/local/lib, /packages, /tmp may use raw host mounts; workspace must use WorkspaceSysFS)", funcNameOrAnon(curFn), callee.Name)
			return
		}
		if callee.Name == "WithDirMount" && guestPath != "/tmp" {
			r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s: wazero.WithDirMount on %q must be read-only (only /tmp scratch is writable)", funcNameOrAnon(curFn), guestPath)
		}
		return
	}

	// Wazero backend experimental/sysfs.FSConfig.WithSysFSMount(fs, guestPath):
	// forbid binding a raw hostDirSysFS (directly or via helper) to a non-trusted path.
	if callee.IsMethod("github.com/tetratelabs/wazero/experimental/sysfs", "FSConfig", "WithSysFSMount") {
		if len(call.Args) < 2 {
			return
		}
		if exprIsRawHostDir(r, modulePath, pkg, f, call.Args[0], producers, rawVars) {
			guestPath, ok := resolveConstantGuestPath(pkg, call.Args[1])
			if !ok || !trustedRawMountRoles[guestPath] {
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s: WithSysFSMount binds raw hostDirSysFS to non-trusted guest path (workspace must use WorkspaceSysFS)", funcNameOrAnon(curFn))
			}
		}
		return
	}

	// Native-AOT backend: if newHostDirSysFS is called outside a trusted
	// nativePreopen role or a tracked helper, inspect at binding site;
	// additionally reject any direct hostDirSysFS composite literal outside
	// newHostDirSysFS itself.
	if isNewHostDirSysFS(modulePath, callee) && len(call.Args) >= 2 {
		// Checked at binding sites (nativePreopen / WithSysFSMount) via producers + rawVars;
		// also disallow calling newHostDirSysFS from portablepython directly.
		if strings.HasSuffix(pkg.Path, "/internal/portablepython") {
			r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s: portablepython must not construct raw hostDirSysFS directly", funcNameOrAnon(curFn))
		}
	}
}

func checkPreopenComposite(
	r *invariants.Run,
	modulePath string,
	pkg *invariants.TypedPackage,
	f *invariants.GoFile,
	curFn *types.Func,
	lit *ast.CompositeLit,
	producers map[invariants.Identity]bool,
	rawVars map[types.Object]bool,
) {
	tv, ok := pkg.Info.Types[lit]
	if !ok || tv.Type == nil {
		return
	}
	var curID invariants.Identity
	if curFn != nil {
		curID, _, _ = invariants.IdentityOf(curFn)
	}
	if isRawHostDirType(modulePath, tv.Type) && !isNewHostDirSysFS(modulePath, curID) {
		r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "%s: constructs hostDirSysFS literal directly outside newHostDirSysFS", funcNameOrAnon(curFn))
		return
	}
	if !isNativePreopenType(modulePath, tv.Type) {
		return
	}
	var guestPathExpr, fsExpr ast.Expr
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				switch id.Name {
				case "guestPath":
					guestPathExpr = kv.Value
				case "fs":
					fsExpr = kv.Value
				}
			}
		} else {
			switch i {
			case 0:
				guestPathExpr = elt
			case 1:
				fsExpr = elt
			}
		}
	}
	if !exprIsRawHostDir(r, modulePath, pkg, f, fsExpr, producers, rawVars) {
		return
	}
	guestPath, ok := resolveConstantGuestPath(pkg, guestPathExpr)
	if !ok || !trustedRawMountRoles[guestPath] {
		r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "%s: nativePreopen binds raw hostDirSysFS to non-trusted guest path (workspace must use WorkspaceSysFS)", funcNameOrAnon(curFn))
	}
}

func funcNameOrAnon(fn *types.Func) string {
	if fn == nil {
		return "<func>"
	}
	return fn.FullName()
}

var _ = token.NoPos
