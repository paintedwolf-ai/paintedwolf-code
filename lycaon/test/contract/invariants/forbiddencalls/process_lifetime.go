package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var processLifetime = []invariants.Invariant{{
	Name:    "prepared-services-end-at-the-typed-door",
	Claim:   "A package that starts a service with StartPrepared reaps it with WaitPrepared. The process may be a relay, whose own exit status is not the service's.",
	Anchors: []invariants.Anchor{invariants.Func("internal/exec", "StartPrepared"), invariants.Func("internal/exec", "WaitPrepared")},
	Check: func(r *invariants.Run) {
		starters := map[string]bool{}
		files := r.GoFiles(invariants.Production, "internal")
		for _, f := range files {
			r.RefsTo(f, f.Syntax(), func(invariants.Reference) { starters[f.Dir] = true },
				invariants.Identity{Pkg: internalExecPkg, Name: "StartPrepared"}, invariants.Identity{Pkg: internalExecPkg, Name: "StartPreparedWith"})
		}
		delete(starters, "internal/exec")
		r.Expect(len(starters), "packages that start a prepared service")
		for _, f := range files {
			if !starters[f.Dir] {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "the exit of a prepared service is read from its process; use exec.WaitPrepared")
			}, invariants.Identity{Pkg: "os/exec", Recv: "Cmd", Name: "Wait"})
		}
	},
}, {
	Name:    "stream-producer-sends-stay-cancelable",
	Claim:   "A collector may abandon a stream on its error path, so every hand-off send in the streaming path selects on ctx.Done(); a bare send strands the producer and holds the response body with it.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/llm/modelcall", "StreamChunk")},
	Check: func(r *invariants.Run) {
		channels := 0
		for _, f := range r.GoFiles(invariants.Production, "internal/llm") {
			channels += len(streamChunkChannels(f.Syntax()))
			for _, send := range bareStreamSends(f.Syntax()) {
				r.ReportAt(send.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(send.Pos())}, "bare send on a stream-chunk channel; select on ctx.Done()")
			}
		}
		r.Expect(channels, "stream-chunk channels in internal/llm")
	},
}, {
	Name:    "program-lookups-use-the-resolved-path",
	Claim:   "Program lookups use the engine's resolved PATH: a GUI-launched engine inherits a minimal process PATH that misses tools every child can run.",
	Anchors: []invariants.Anchor{invariants.Func("internal/exec", "LookPath"), invariants.Func("internal/exec", "EffectivePathValue")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/exec/resolved_path.go:EffectivePathValue", Reason: "process fallback when no engine path is configured"},
		{Call: "check", Finding: "violation", Key: "internal/exec/resolved_path.go:<package>", Reason: "binds the executable lookup for the shared resolver"},
		{Call: "check", Finding: "violation", Key: "internal/exec/protected_launch_linux.go:init", Reason: "resolves protected launch helpers before startup"},
		{Call: "check", Finding: "violation", Key: "internal/exec/protected_launch_linux.go:resolveRelayedProgram", Reason: "resolves the program in the relay environment"},
		{Call: "check", Finding: "violation", Key: "internal/confine/helper.go:runHelper", Reason: "resolves the target after entering confinement"},
	},
	Check: func(r *invariants.Run) {
		lookPath := invariants.Identity{Pkg: "os/exec", Name: "LookPath"}
		envTargets := []invariants.Identity{
			{Pkg: "os", Name: "Getenv"},
			{Pkg: "os", Name: "LookupEnv"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "os/exec.LookPath searches the process PATH; use internal/exec")
			}, lookPath)
			r.CallsTo(f, f.Syntax(), invariants.AcceptUse("an injected lookup does not select an environment key"), func(call *ast.CallExpr, id invariants.Identity) {
				key, status := r.StringValue(f, r.Argument(call, 0), invariants.AcceptUse("runtime keys do not hardcode PATH"))
				if status == invariants.StringConstant && key == "PATH" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "os.%s(\"PATH\") reads the process PATH, use exec.EffectivePathValue", id.Name)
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
	Name:    "worker-claims-publish-prepared-branches",
	Claim:   "Job and lane claims create their branch and save its source snapshot through one guarded publication.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workerlane", "Preparation.Publish")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/workerlane/preparation.go:Preparation.Publish", Reason: "holds the view until the caller records its binding"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/worker", "internal/workerlane") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "CreateWorkerBranch", "CreateStackedWorkerBranch", "SaveBranchSourceSnapshot":
						r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}, "%s bypasses workspace publication", sel.Sel.Name)
					}
				}
				return true
			})
		}
	},
}, {
	// The engine serves the view itself, so a child that enters it before exec can
	// hang the engine.
	Name:    "worker-view-processes-enter-through-the-launch-helper",
	Claim:   "Worker view processes use the launch helper to avoid entering an in-process mount before exec.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/exec", "ExecOpts.Dir")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/exec/pipeline.go", Reason: "records the requested directory on a scratch command that is never started; the launch pins it for the helper"},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_pin_binding.go", Reason: "clears Dir on the helper command, which is what makes entry happen after exec"},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_attributes_unix.go", Reason: "starts a limit probe at the filesystem root, which is never a view"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if setsCommandDir(n) {
					r.ReportAt(n.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "sets a raw working directory; start through internal/exec with ExecOpts.Dir")
				}
				return true
			})
		}
	},
}, {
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
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s on a view path consumer; flush through internal/fssync and map nothing", name)
				}
			})
		}
	},
}, {
	Name:  "worker-summary-cards-append-through-cards-project",
	Claim: "Worker summary cards are appended once and never rewritten, so only workerCompletionMessage builds one and worker results reach no query that updates messages.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/session/workerresults", "Cards.ProjectOccurrence"),
		invariants.Decl("internal/session/workerresults", "TranscriptWriter"),
		invariants.Package("internal/session/store"),
		invariants.Decl("pkg/api", "Message.WorkerSummary"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "github.com/lycaon/lycaon/internal/llm/compaction.ContextMessageToAPI", Reason: "compaction round-trip projection copies existing WorkerSummary onto in-memory api.Message"},
		{Call: "check", Finding: "violation", Key: "(github.com/lycaon/lycaon/internal/llm/modelcall.CompletionRequest).HoldSources", Reason: "HoldSources strips SourceContext from a cloned in-memory api.Message.WorkerSummary before model request dispatch/logging"},
		{Call: "check", Finding: "violation", Key: "github.com/lycaon/lycaon/internal/messageview.projectMessages", Reason: "read-only transcript view projection attaches latest persisted summary onto in-memory api.Message before wire conversion"},
		{Call: "check", Finding: "violation", Key: "internal/session/workerresults/cards.go:<package>:Append", Reason: "after it stores a tool result, Append adds the effects held for that result; a worker card has no tool result"},
	},
	Check: func(r *invariants.Run) {
		const writerSymbol = workerResultsPath + ".workerCompletionMessage"
		pkgs := r.TypedPackages(invariants.Source...)
		updates := loadTranscriptUpdates(r, pkgs)
		writes := 0
		for _, pkg := range pkgs {
			if pkg.Path == workerResultsPath {
				reportCardUpdates(r, pkg, updates)
			}
			for _, file := range pkg.Syntax() {
				inspectWorkerSummaryWrites(pkg.Info, file, func(pos token.Pos, caller string) {
					writes++
					if caller != writerSymbol {
						r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: caller}, "%s writes api.Message.WorkerSummary outside workerCompletionMessage", caller)
					}
				})
			}
		}
		r.Expect(writes, "typed writes to api.Message.WorkerSummary")
	},
}, {
	// A worker's folder can hold the only copy of its work. The removal deletes a
	// folder that is present only for a proof carrying that folder's identity, so
	// each place that makes such a proof is named here with what it checked.
	// worker-folder-references names the callers of the removal.
	Name:  "worker-branches-are-removed-with-consent",
	Claim: "Only a place that has checked a worker's folder makes the proof that lets the folder be removed.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/workspace", "verifiedTree"),
		invariants.Func("internal/workspace", "verifiedTree.validate"),
		invariants.Func("internal/workspace", "removeVerifiedTree"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_inspection.go:accountBranchFiles", Reason: "accounted for every file in the folder and saved that as its release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_release.go:removeReleasedTree", Reason: "compares the folder with its saved release or inspects it before the removal"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_create.go:(*Manager).createBranchSkeleton", Reason: "names the folder this call has just made, which is removed only while it is empty"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:evictTree", Reason: "finishes an eviction whose folder has already moved, under its saved release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Manager).rebuildWorkerWorkspace", Reason: "finishes an eviction whose folder has already moved, under its saved release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Binding).withdrawReplacement", Reason: "names the replacement this rebuild made, which is removed only while it is empty"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/unfinished.go:(*Manager).DiscardUnboundBranch", Reason: "checks that an unfinished preparation still has the folder it recorded"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/workspace") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				if name, ok := lit.Type.(*ast.Ident); ok && name.Name == "verifiedTree" && namesFolder(lit) {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "makes the proof that lets a worker's folder be removed; take it from InspectBranch")
				}
				return true
			})
		}
	},
}, {
	Name:  "worker-result-facts-built-in-one-place",
	Claim: "workerstate.ResultFacts is constructed in one production function (workerops.Reader.resultFactsForRound) so no caller can drift on the facts that govern result operations.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/workerstate", "ResultFacts"),
		invariants.Func("internal/workerops", "Reader.resultFactsForRound"),
	},
	Check: func(r *invariants.Run) {
		const (
			ownerPkg = "github.com/lycaon/lycaon/internal/workerops"
			ownerFn  = "resultFactsForRound"
			factPkg  = "github.com/lycaon/lycaon/internal/workerstate"
		)
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, f := range pkg.Files {
				if f.IsTest {
					continue
				}
				f.Funcs(func(fn *ast.FuncDecl) {
					if fn.Body == nil {
						return
					}
					if pkg.Path == ownerPkg && fn.Name.Name == ownerFn {
						return
					}
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						lit, ok := n.(*ast.CompositeLit)
						if !ok || len(lit.Elts) == 0 {
							return true
						}
						if named, ok := pkg.Info.TypeOf(lit).(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil &&
							named.Obj().Pkg().Path() == factPkg && named.Obj().Name() == "ResultFacts" {
							r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + fn.Name.Name}, "constructs workerstate.ResultFacts outside workerops.Reader.resultFactsForRound")
						}
						return true
					})
				})
			}
		}
	},
}, {
	Name:  "worker-result-rounds-grouped-in-one-place",
	Claim: "overlayplan.LatestResult is constructed in one production function (workerroster.Source.LatestResults) so the merge plan and a promotion preview agree on the rounds that land with a result.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/overlayplan", "LatestResult"),
		invariants.Func("internal/workerroster", "Source.LatestResults"),
	},
	Check: func(r *invariants.Run) {
		const (
			ownerPkg = "github.com/lycaon/lycaon/internal/workerroster"
			ownerFn  = "LatestResults"
			planPkg  = "github.com/lycaon/lycaon/internal/overlayplan"
		)
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, f := range pkg.Files {
				if f.IsTest {
					continue
				}
				f.Funcs(func(fn *ast.FuncDecl) {
					if fn.Body == nil {
						return
					}
					if pkg.Path == ownerPkg && fn.Name.Name == ownerFn {
						return
					}
					ast.Inspect(fn.Body, func(n ast.Node) bool {
						lit, ok := n.(*ast.CompositeLit)
						if !ok || len(lit.Elts) == 0 {
							return true
						}
						if named, ok := pkg.Info.TypeOf(lit).(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil &&
							named.Obj().Pkg().Path() == planPkg && named.Obj().Name() == "LatestResult" {
							r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + fn.Name.Name}, "constructs overlayplan.LatestResult outside workerroster.Source.LatestResults")
						}
						return true
					})
				})
			}
		}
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

// namesFolder reports whether a verifiedTree literal carries an identity.
// Without one it cannot remove a folder that is present.
func namesFolder(lit *ast.CompositeLit) bool {
	return slices.ContainsFunc(lit.Elts, func(elt ast.Expr) bool {
		field, keyed := elt.(*ast.KeyValueExpr)
		if !keyed {
			return true
		}
		name, ok := field.Key.(*ast.Ident)
		return ok && name.Name == "identity"
	})
}
