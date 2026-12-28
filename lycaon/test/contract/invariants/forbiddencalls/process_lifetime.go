package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var processLifetime = []invariants.Invariant{{
	// A collector may abandon a stream on its error path, so every hand-off
	// send in the streaming path selects on ctx.Done(); a bare send strands
	// the producer and holds the response body with it.
	Name:    "stream-producer-sends-stay-cancelable",
	Claim:   "A collector may abandon a stream on its error path, so every hand-off send in the streaming path selects on ctx.Done(); a bare send strands the producer and holds the response body with it.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/llm/modelcall", "StreamChunk")},
	Check: func(r *invariants.Run) {
		channels := 0
		for _, f := range r.GoFiles(invariants.Production, "internal/llm") {
			channels += len(streamChunkChannels(f.Syntax()))
			for _, send := range bareStreamSends(f.Syntax()) {
				r.ReportAt(send.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(send.Pos())}, "bare send on a stream-chunk channel; select on ctx.Done()")
			}
		}
		r.Expect(channels, "stream-chunk channels in internal/llm")
	},
}, {
	// Program lookups use the engine's resolved PATH: a GUI-launched engine
	// inherits a minimal process PATH that misses tools every child can run.
	Name:    "program-lookups-use-the-resolved-path",
	Claim:   "Program lookups use the engine's resolved PATH: a GUI-launched engine inherits a minimal process PATH that misses tools every child can run.",
	Anchors: []invariants.Anchor{invariants.Func("internal/exec", "LookPath"), invariants.Func("internal/exec", "EffectivePathValue")},
	Check: func(r *invariants.Run) {
		lookPath := invariants.Identity{Pkg: "os/exec", Name: "LookPath"}
		envTargets := []invariants.Identity{
			{Pkg: "os", Name: "Getenv"},
			{Pkg: "os", Name: "LookupEnv"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if invariants.Under(f, "internal/exec", "internal/confine") {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "os/exec.LookPath searches the process PATH; use internal/exec")
			}, lookPath)
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					// Call-only: value uses (such as an injected lookup) have no argument to inspect.
					return
				}
				call := ref.Node.(*ast.CallExpr)
				if len(call.Args) > 0 {
					if value, _ := invariants.LiteralString(call.Args[0]); value == "PATH" {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "os.%s(\"PATH\") reads the process PATH; use exec.EffectivePathValue", ref.Object.Name)
					}
				}
			}, envTargets...)
		}
	},
}}

// bareStreamSends returns sends on a stream-chunk channel outside a select,
// in functions that do not make their own buffered stream.
func bareStreamSends(f *ast.File) []*ast.SendStmt {
	channels := streamChunkChannels(f)
	var out []*ast.SendStmt
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || buffersItsOwnStream(fn) {
			continue
		}
		var selects []*ast.SelectStmt
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectStmt:
				selects = append(selects, node)
			case *ast.SendStmt:
				ident, ok := node.Chan.(*ast.Ident)
				if !ok || !channels[ident.Name] {
					return true
				}
				for _, sel := range selects {
					if sel.Pos() <= node.Pos() && node.End() <= sel.End() {
						return true
					}
				}
				out = append(out, node)
			}
			return true
		})
	}
	return out
}

// buffersItsOwnStream reports whether fn creates its stream channel with a
// positive buffer, which is the precondition a "cannot block" declaration rests
// on.
func buffersItsOwnStream(fn *ast.FuncDecl) bool {
	buffered := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		fnIdent, ok := call.Fun.(*ast.Ident)
		if !ok || fnIdent.Name != "make" {
			return true
		}
		ch, ok := call.Args[0].(*ast.ChanType)
		if !ok {
			return true
		}
		if invariants.TypeName(ch.Value) != "StreamChunk" {
			return true
		}
		lit, ok := call.Args[1].(*ast.BasicLit)
		if ok && lit.Kind == token.INT && lit.Value != "0" {
			buffered = true
		}
		return true
	})
	return buffered
}

// streamChunkChannels names the identifiers in a file that carry StreamChunk:
// channels made with make(chan StreamChunk, …) and parameters declared as one.
func streamChunkChannels(f *ast.File) map[string]bool {
	names := map[string]bool{}

	isStreamChunkChan := func(expr ast.Expr) bool {
		ch, ok := expr.(*ast.ChanType)
		if !ok {
			return false
		}
		return invariants.TypeName(ch.Value) == "StreamChunk"
	}

	ast.Inspect(f, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range node.Rhs {
				call, ok := rhs.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					continue
				}
				fnIdent, ok := call.Fun.(*ast.Ident)
				if !ok || fnIdent.Name != "make" || !isStreamChunkChan(call.Args[0]) {
					continue
				}
				if i < len(node.Lhs) {
					if lhs, ok := node.Lhs[i].(*ast.Ident); ok {
						names[lhs.Name] = true
					}
				}
			}
		case *ast.FuncType:
			if node.Params == nil {
				return true
			}
			for _, param := range node.Params.List {
				if !isStreamChunkChan(param.Type) {
					continue
				}
				for _, name := range param.Names {
					names[name.Name] = true
				}
			}
		}
		return true
	})
	return names
}

var workerViews = []invariants.Invariant{{
	// A worker view is served inside the engine, so a child entering one
	// before exec can hang the engine under GC. Processes start through
	// internal/exec, whose helper enters the directory after exec.
	Name:    "worker-view-processes-enter-through-the-launch-helper",
	Claim:   "A worker view is served inside the engine, so a child entering one before exec can hang the engine under GC.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/exec", "ExecOpts.Dir")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/exec/pipeline.go", Reason: "records the requested directory on a scratch command that is never started; the launch pins it for the helper"},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_pin_binding.go", Reason: "clears Dir on the helper command, which is what makes entry happen after exec"},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_attributes_unix.go", Reason: "starts a limit probe at the filesystem root, which is never a view"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if setsCommandDir(n) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
					r.ReportAt(n.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(n.Pos())}, "sets a raw working directory; start through internal/exec with ExecOpts.Dir")
				}
				return true
			})
		}
	},
}, {
	// View path consumers flush through internal/fssync and map nothing: the
	// server runs in this process, so a blocking flush or page fault there
	// can stop the engine.
	Name:    "view-path-consumers-flush-through-fssync",
	Claim:   "View path consumers flush through internal/fssync and map nothing: the server runs in this process, so a blocking flush or page fault there can stop the engine.",
	Anchors: []invariants.Anchor{invariants.Package("internal/fssync")},
	Check: func(r *invariants.Run) {
		dirs := []string{"internal/workspace", "internal/worker", "internal/session", "internal/tools", "internal/toolhost",
			"internal/layeredfs/consumer", "internal/api/sourceapi"}
		for _, f := range r.GoFiles(invariants.Production, dirs...) {
			// Match zero-arg Sync and Mmap by name so interfaces and other types
			// carrying these methods are caught alongside os.File and syscall/unix.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if name := invariants.CalleeName(call); name == "Sync" && len(call.Args) == 0 || name == "Mmap" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s on a view path consumer; flush through internal/fssync and map nothing", name)
				}
			})
		}
	},
}, {
	// Worker summary cards are append-only: only workerCompletionMessage
	// constructs new api.Message values carrying WorkerSummary (outside
	// declared SQL hydration and compaction round-trip projection), and
	// internal/session/workerresults never invokes typed transcript-update
	// methods on persisted rows.
	Name:  "worker-summary-cards-append-through-cards-project",
	Claim: "Worker summary cards are append-only: only workerCompletionMessage constructs new api.Message values carrying WorkerSummary (outside declared SQL hydration and compaction round-trip projection), and internal/session/workerresults never invokes typed transcript-update methods on persisted rows.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/session/workerresults", "Cards.ProjectOccurrence"),
		invariants.Decl("pkg/api", "Message.WorkerSummary"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "github.com/lycaon/lycaon/internal/llm/compaction.ContextMessageToAPI", Reason: "compaction round-trip projection copies existing WorkerSummary onto in-memory api.Message"},
		{Call: "check", Finding: "violation", Key: "github.com/lycaon/lycaon/internal/messageview.projectMessages", Reason: "read-only transcript view projection attaches latest persisted summary onto in-memory api.Message before wire conversion"},
	},
	Check: func(r *invariants.Run) {
		const (
			workerResultsPkg = "github.com/lycaon/lycaon/internal/session/workerresults"
			ownerSymbol      = workerResultsPkg + ".workerCompletionMessage"
		)
		writes := 0
		workerResultsPkgs := 0
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			pkgPath := pkg.Path
			if pkgPath == workerResultsPkg {
				workerResultsPkgs++
			}
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				if pkgPath == workerResultsPkg {
					invariants.CallExprs(syntax[i], func(call *ast.CallExpr) {
						res := r.ResolveCall(f, call)
						if !res.IsResolved() {
							return
						}
						id := res.Object
						if isTranscriptUpdateCallee(id) {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "workerresults calls transcript update %s; append worker summaries through Cards.ProjectOccurrence", id)
						}
					})
				}
				inspectWorkerSummaryWrites(pkg.Info, syntax[i], func(pos token.Pos, owner string) {
					writes++
					if owner == ownerSymbol || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: owner}) {
						return
					}
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s writes api.Message.WorkerSummary outside workerCompletionMessage", owner)
				})
			}
		}
		r.Expect(writes, "typed writes to api.Message.WorkerSummary")
		r.Expect(workerResultsPkgs, "typed package internal/session/workerresults")
	},
}}

func inspectWorkerSummaryWrites(info *types.Info, file *ast.File, onWrite func(pos token.Pos, owner string)) {
	checkExpr := func(expr ast.Expr, owner string) {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok {
			return
		}
		if isAPIMessageWorkerSummarySelection(info.Selections[sel]) {
			onWrite(sel.Pos(), owner)
		}
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		owner := funcSymbolName(info, fn)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CompositeLit:
				if !isAPIMessageType(info.TypeOf(node)) {
					return true
				}
				for _, elt := range node.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					ident, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					if isAPIMessageWorkerSummaryField(info.Uses[ident]) {
						onWrite(kv.Pos(), owner)
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range node.Lhs {
					checkExpr(lhs, owner)
				}
			case *ast.UnaryExpr:
				if node.Op == token.AND {
					checkExpr(node.X, owner)
				}
			}
			return true
		})
	}
}

func funcSymbolName(info *types.Info, fn *ast.FuncDecl) string {
	if obj, ok := info.Defs[fn.Name].(*types.Func); ok && obj != nil {
		return obj.FullName()
	}
	return fn.Name.Name
}

func isAPIMessageType(t types.Type) bool {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/pkg/api" &&
		named.Obj().Name() == "Message"
}

func isAPIMessageWorkerSummaryField(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && v.IsField() && v.Name() == "WorkerSummary" &&
		v.Pkg() != nil && v.Pkg().Path() == "github.com/lycaon/lycaon/pkg/api"
}

func isAPIMessageWorkerSummarySelection(sel *types.Selection) bool {
	if sel == nil || sel.Kind() != types.FieldVal {
		return false
	}
	return isAPIMessageType(sel.Recv()) && isAPIMessageWorkerSummaryField(sel.Obj())
}

func isTranscriptUpdateCallee(fn invariants.Identity) bool {
	switch fn.Pkg {
	case "github.com/lycaon/lycaon/internal/session/store",
		"github.com/lycaon/lycaon/internal/session/transcript",
		"github.com/lycaon/lycaon/internal/db":
		return fn.Name == "UpdateMessage" || fn.Name == "UpdateMessageToolResult"
	default:
		return false
	}
}

// setsCommandDir recognizes `<cmd>.Dir = ...`, including tuple assignments, and `exec.Cmd{Dir: ...}`.
func setsCommandDir(n ast.Node) bool {
	switch node := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range node.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "Dir" && commandLikeName(sel.X) {
				return true
			}
		}
	case *ast.CompositeLit:
		sel, ok := node.Type.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Cmd" {
			return false
		}
		for _, elt := range node.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Dir" {
					return true
				}
			}
		}
	}
	return false
}

// commandLikeName limits the check to os/exec commands by the receiver's name, which is the only
// fact a syntax scan has; other types with a Dir field use other names in this tree.
func commandLikeName(x ast.Expr) bool {
	id, ok := x.(*ast.Ident)
	if !ok {
		return false
	}
	name := strings.ToLower(id.Name)
	return name == "c" || strings.Contains(name, "cmd") || strings.Contains(name, "command") || strings.Contains(name, "proc") || name == "final"
}
