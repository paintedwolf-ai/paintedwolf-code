package forbiddencalls

import (
	"go/ast"
	"go/build"
	"go/token"
	"runtime"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var catalogSQLiteTargets = []invariants.Identity{
	{Pkg: "database/sql", Name: "Open"},
	{Pkg: "database/sql", Name: "OpenDB"},
	{Pkg: "modernc.org/sqlite", Name: "NewConnector"},
}

// Catalog connections are charged on driver connect/close. Returning a DB
// pool from an uncharged open silently bypasses physical connection ownership.
var descriptorAdmission = []invariants.Invariant{{
	Name:    "catalog-sqlite-opens-use-admission",
	Claim:   "Catalog SQLite opens use descriptor admission so concurrent opens stay bounded.",
	Anchors: []invariants.Anchor{invariants.Func("internal/db", "OpenCatalog")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/sourcecatalog") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "catalog SQLite requires db.OpenCatalog for physical handle admission")
			}, catalogSQLiteTargets...)
		}
	}},
}

// Named physical allocation sites must follow their typed owner's gate.
// The native open is also required so a renamed or indirect allocation cannot
// silently make this check vacuous. Runtime tests cover error and close paths.
type admissionDoor struct{ dir, owner, gate, open string }

const engineInternal = "github.com/lycaon/lycaon/internal/"

func descriptorOpeningOrder() []invariants.Invariant {
	var rules []invariants.Invariant
	for _, door := range []admissionDoor{
		{"pathnotice", "kernel.add", "descriptors.TryAcquire", "os.OpenFile"},
		{"pathnotice", "newKernel", "descriptors.TryAcquire", "golang.org/x/sys/unix.InotifyInit1"},
		{"scratch", "backingStore.open", "descriptors.TryAcquire", "scratch.OpenAnonymous"},
		{"sourcecatalog", "newStructuralScanDirectoryCache", "descriptors.TryAcquire", "sourcecatalog.openStructuralScanCacheRootFile"},
		{"sourcecatalog", "structuralScanDirectoryCache.remember", "descriptors.TryAcquire", "sourcecatalog.duplicateStructuralScanDirectoryFile"},
		{"repochange", "admitFSEventStream", "descriptors.TryAcquire", "repochange.startFSEventStreamPaths"},
		{"repochange", "fsnotifyMux.subscribe", "descriptors.TryAcquire", "repochange.newBackendStream"},
		{"session/store", "sqlTurns.SettleTurnWithHandoff", "session/store.acquireTurnStorage", "session/store.finishTurnSQL"},
		{"session/store", "publishModelOutput", "session/store.acquireTurnStorage", "session/store.publish"},
		{"db", "boundedConnector.Connect", "descriptors.TryAcquire", "database/sql/driver.Connect"},
		{"exec", "StartPTY", "exec.pipelineLease", "exec.newRunGuard"},
		{"exec", "StartPipelineAsync", "exec.pipelineLease", "exec.openStdin"},
		{"exec", "runPipeline", "exec.pipelineLease", "exec.openStdin"},
		{"descriptors", "Controller.listen", "descriptors.TryAcquire", "net.Listen"},
		{"descriptors", "listener.Accept", "descriptors.tryLocked", "net.Accept"},
		{"descriptors", "ListenUnix", "descriptors.TryAcquire", "descriptors.open"},
		{"descriptors", "UnixListener.AcceptUnix", "descriptors.Acquire", "net.AcceptUnix"},
		{"socketref", "Open", "descriptors.TryAcquire", "socketref.openNative"},
		{"socketref", "startDatagramEndpoint", "descriptors.TryAcquire", "net.ListenUnixgram"},
		{"socketref", "descriptorCustody.read", "descriptors.TryAcquire", "golang.org/x/sys/unix.Recvmsg"},
		{"confine/linuxsandbox/sessionipc", "Registry.Channel", "descriptors.TryAcquire", "golang.org/x/sys/unix.Openat2"},
		{"confine", "socketCommandFiles", "descriptors.TryAcquire", "socketref.Duplicate"},
		{"hostpower", "platformInhibitor.Acquire", "descriptors.TryAcquire", "hostpower.acquire"},
		{"gitexec", "sessionAgentSocket", "descriptors.TryAcquire", "linuxbus.ConnectSession"},
		{"descriptors", "Controller.Dial", "descriptors.TryAcquire", "descriptors.next"},
	} {
		switch door.dir {
		case "pathnotice":
			if (door.owner == "kernel.add" && runtime.GOOS != "darwin") ||
				(door.owner == "newKernel" && runtime.GOOS != "linux") {
				continue
			}
		case "repochange":
			darwinNative := runtime.GOOS == "darwin" && build.Default.CgoEnabled
			if (door.owner == "admitFSEventStream" && !darwinNative) ||
				(door.owner == "fsnotifyMux.subscribe" && darwinNative) {
				continue
			}
		case "hostpower", "gitexec", "confine", "confine/linuxsandbox/sessionipc":
			if runtime.GOOS != "linux" {
				continue
			}
		case "socketref":
			if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
				continue
			}
		}
		rules = append(rules, door.rule())
	}
	return rules
}

func (door admissionDoor) rule() invariants.Invariant {
	dir := "internal/" + door.dir
	return invariants.Invariant{
		Name:    "descriptor-open-after-admission-" + strings.ReplaceAll(door.owner, ".", "-"),
		Claim:   door.owner + " must reserve descriptor capacity before opening a resource so concurrent work stays within the host limit.",
		Anchors: []invariants.Anchor{invariants.Func(dir, door.owner)},
		Check: func(r *invariants.Run) {
			pkg := r.TypedPackage(dir)
			var fn *ast.FuncDecl
			var fnFile *invariants.GoFile
			for i, file := range pkg.Syntax() {
				for _, decl := range file.Decls {
					if candidate, ok := decl.(*ast.FuncDecl); ok && funcKey(candidate) == door.owner {
						fn = candidate
						fnFile = pkg.Files[i]
					}
				}
			}
			if fn == nil {
				r.ReportAt(pkg.Syntax()[0].Package, invariants.ID{Call: "check", Finding: "violation", Key: door.owner}, "missing active implementation of %s", door.owner)
				return
			}
			callTarget := func(call *ast.CallExpr) string {
				res := r.ResolveCall(fnFile, call)
				switch {
				case res.IsResolved() && res.Object.Pkg != "":
					return strings.TrimPrefix(res.Object.Pkg, engineInternal) + "." + res.Object.Name
				case res.IsDynamicCall():
					if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
						return door.dir + "." + id.Name
					}
				}
				return ""
			}
			var gates, opens []token.Pos
			invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
				switch callTarget(call) {
				case door.gate:
					gates = append(gates, call.Pos())
				case door.open:
					opens = append(opens, call.Pos())
				}
			})
			if len(gates) == 0 || len(opens) == 0 {
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: door.owner}, "%s must reserve via %s before %s", door.owner, door.gate, door.open)
				return
			}
			// Every open call must be preceded by a gate call in the same or an
			// enclosing statement list so a conditional gate cannot be bypassed
			// by an unconditional or sibling-branch open.
			if !blockGuardsAllOpens(fn.Body, false, callTarget, door.gate, door.open) {
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: door.owner}, "%s reaches %s without an unconditionally preceding %s", door.owner, door.open, door.gate)
			}
		},
	}
}

func blockGuardsAllOpens(block *ast.BlockStmt, guarded bool, callTarget func(*ast.CallExpr) string, gate, open string) bool {
	if block == nil {
		return true
	}
	for _, stmt := range block.List {
		if !stmtGuardsAllOpens(stmt, &guarded, callTarget, gate, open) {
			return false
		}
	}
	return true
}

func stmtGuardsAllOpens(stmt ast.Stmt, guarded *bool, callTarget func(*ast.CallExpr) string, gate, open string) bool {
	if stmt == nil {
		return true
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return blockGuardsAllOpens(s, *guarded, callTarget, gate, open)
	case *ast.IfStmt:
		localGuarded := *guarded
		if s.Init != nil && !stmtGuardsAllOpens(s.Init, &localGuarded, callTarget, gate, open) {
			return false
		}
		if !exprGuardsAllOpens(s.Cond, &localGuarded, callTarget, gate, open) {
			return false
		}
		if !blockGuardsAllOpens(s.Body, localGuarded, callTarget, gate, open) {
			return false
		}
		if s.Else != nil {
			elseGuarded := localGuarded
			if !stmtGuardsAllOpens(s.Else, &elseGuarded, callTarget, gate, open) {
				return false
			}
		}
		return true
	case *ast.ForStmt:
		localGuarded := *guarded
		if s.Init != nil && !stmtGuardsAllOpens(s.Init, &localGuarded, callTarget, gate, open) {
			return false
		}
		if s.Cond != nil && !exprGuardsAllOpens(s.Cond, &localGuarded, callTarget, gate, open) {
			return false
		}
		if s.Post != nil && !stmtGuardsAllOpens(s.Post, &localGuarded, callTarget, gate, open) {
			return false
		}
		return blockGuardsAllOpens(s.Body, localGuarded, callTarget, gate, open)
	case *ast.RangeStmt:
		localGuarded := *guarded
		if !exprGuardsAllOpens(s.X, &localGuarded, callTarget, gate, open) {
			return false
		}
		return blockGuardsAllOpens(s.Body, localGuarded, callTarget, gate, open)
	case *ast.SwitchStmt:
		localGuarded := *guarded
		if s.Init != nil && !stmtGuardsAllOpens(s.Init, &localGuarded, callTarget, gate, open) {
			return false
		}
		if s.Tag != nil && !exprGuardsAllOpens(s.Tag, &localGuarded, callTarget, gate, open) {
			return false
		}
		for _, clause := range s.Body.List {
			cc, ok := clause.(*ast.CaseClause)
			if !ok {
				continue
			}
			cg := localGuarded
			for _, sub := range cc.Body {
				if !stmtGuardsAllOpens(sub, &cg, callTarget, gate, open) {
					return false
				}
			}
		}
		return true
	case *ast.SelectStmt:
		for _, clause := range s.Body.List {
			cc, ok := clause.(*ast.CommClause)
			if !ok {
				continue
			}
			cg := *guarded
			for _, sub := range cc.Body {
				if !stmtGuardsAllOpens(sub, &cg, callTarget, gate, open) {
					return false
				}
			}
		}
		return true
	default:
		ok := true
		invariants.CallExprs(stmt, func(call *ast.CallExpr) {
			switch callTarget(call) {
			case gate:
				*guarded = true
			case open:
				if !*guarded {
					ok = false
				}
			}
		})
		return ok
	}
}

func exprGuardsAllOpens(expr ast.Expr, guarded *bool, callTarget func(*ast.CallExpr) string, gate, open string) bool {
	if expr == nil {
		return true
	}
	ok := true
	invariants.CallExprs(expr, func(call *ast.CallExpr) {
		switch callTarget(call) {
		case gate:
			*guarded = true
		case open:
			if !*guarded {
				ok = false
			}
		}
	})
	return ok
}
