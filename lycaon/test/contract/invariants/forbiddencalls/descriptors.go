package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"runtime"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Catalog connections are charged on driver connect/close. Returning a DB
// pool from an uncharged open silently bypasses physical connection ownership.
var descriptorAdmission = []invariants.Invariant{{
	Name:    "catalog-sqlite-opens-use-admission",
	Anchors: []invariants.Anchor{invariants.Func("internal/db", "OpenCatalog")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/sourcecatalog") {
			f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
				if (pkg == "database/sql" && (name == "Open" || name == "OpenDB")) || (pkg == "modernc.org/sqlite" && name == "NewConnector") {
					r.ReportAt(sel.Pos(), "catalog SQLite requires db.OpenCatalog for physical handle admission")
				}
			})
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
		{"scratch", "backingStore.open", "descriptors.TryAcquire", "scratch.OpenAnonymous"},
		{"sourcecatalog", "newStructuralScanDirectoryCache", "descriptors.TryAcquire", "sourcecatalog.openStructuralScanCacheRootFile"},
		{"sourcecatalog", "structuralScanDirectoryCache.remember", "descriptors.TryAcquire", "sourcecatalog.duplicateStructuralScanDirectoryFile"},
		{"repochange", "admitFSEventStream", "descriptors.TryAcquire", "repochange.startFSEventStreamPaths"},
		{"repochange", "fsnotifyMux.subscribe", "descriptors.TryAcquire", "repochange.newBackendStream"},
		{"session/store", "sqlTurns.SettleTurn", "session/store.acquireTurnStorage", "session/store.finishTurnSQL"},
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
		Anchors: []invariants.Anchor{invariants.Func(dir, door.owner)},
		Check: func(r *invariants.Run) {
			pkg := r.TypedPackage(dir)
			var fn *ast.FuncDecl
			for _, file := range pkg.Syntax() {
				for _, decl := range file.Decls {
					if candidate, ok := decl.(*ast.FuncDecl); ok && funcKey(candidate) == door.owner {
						fn = candidate
					}
				}
			}
			if fn == nil {
				if door.dir != "repochange" {
					r.Report("missing active implementation of %s", door.owner)
				}
				return // each platform compiles its own native watch backend
			}
			var firstGate, firstOpen token.Pos

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var obj types.Object
				switch fun := ast.Unparen(call.Fun).(type) {
				case *ast.Ident:
					obj = pkg.Info.Uses[fun]
				case *ast.SelectorExpr:
					obj = pkg.Info.Uses[fun.Sel]
				}
				if obj == nil || obj.Pkg() == nil {
					return true
				}
				target := strings.TrimPrefix(obj.Pkg().Path(), engineInternal) + "." + obj.Name()

				if target == door.gate && firstGate == token.NoPos {
					firstGate = call.Pos()
				}
				if target == door.open && firstOpen == token.NoPos {
					firstOpen = call.Pos()
				}
				return true
			})
			if firstGate == token.NoPos || firstOpen == token.NoPos || firstGate >= firstOpen {
				r.ReportAt(fn.Pos(), "%s must reserve via %s before %s", door.owner, door.gate, door.open)
			}
		},
	}
}
