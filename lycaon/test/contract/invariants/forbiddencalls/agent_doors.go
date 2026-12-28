package forbiddencalls

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// agentAdapterPackages reach files on an agent's behalf through
// ProgramPaths, projectpaths and fseffect, which hold the admitted object.
var agentAdapterPackages = []string{"internal/tools/native", "internal/httpaction", "internal/commandprogram"}

// agentReachablePackages run on an agent's behalf.
var agentReachablePackages = append([]string{"internal/toolexecution", "internal/webresearch"}, agentAdapterPackages...)

// agentForbiddenRefs bypass the launch and network doors: a host launch or
// host Git purpose carries no agent confinement, os/exec starts a process
// outside the launch plan, and the default HTTP client dials without
// destination admission.
var agentForbiddenPkgs = []string{
	"github.com/lycaon/lycaon/internal/exec",
	"github.com/lycaon/lycaon/internal/gitexec",
	"os/exec",
	"net/http",
	"net",
}

var agentForbiddenTargets = []invariants.Identity{
	{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "HostLaunch"},
	{Pkg: "github.com/lycaon/lycaon/internal/gitexec", Name: "WithHostPurpose"},
	{Pkg: "os/exec", Name: "Command"},
	{Pkg: "os/exec", Name: "CommandContext"},
	{Pkg: "net/http", Name: "Get"},
	{Pkg: "net/http", Name: "Head"},
	{Pkg: "net/http", Name: "Post"},
	{Pkg: "net/http", Name: "PostForm"},
	{Pkg: "net/http", Name: "NewRequest"},
	{Pkg: "net/http", Name: "NewRequestWithContext"},
	{Pkg: "net/http", Name: "DefaultClient"},
	{Pkg: "net/http", Name: "DefaultTransport"},
	{Pkg: "net", Name: "Dial"},
	{Pkg: "net", Name: "DialTimeout"},
	{Pkg: "net", Name: "DialTCP"},
	{Pkg: "net", Name: "DialUDP"},
	{Pkg: "net", Name: "DialUnix"},
	{Pkg: "net", Name: "DialIP"},
}

// agentForbiddenBuilds reach the network without destination admission
// when an agent package builds its own.
var agentForbiddenBuilds = map[string][]string{
	"net/http": {"Client", "Transport"},
	"net":      {"Dialer"},
}

// rawFilesystemTargets reopen or change a pathname outside the door.
var rawFilesystemTargets = []invariants.Identity{
	{Pkg: "os", Name: "Open"},
	{Pkg: "os", Name: "OpenFile"},
	{Pkg: "os", Name: "ReadFile"},
	{Pkg: "os", Name: "WriteFile"},
	{Pkg: "os", Name: "Create"},
	{Pkg: "os", Name: "CreateTemp"},
	{Pkg: "os", Name: "Remove"},
	{Pkg: "os", Name: "RemoveAll"},
	{Pkg: "os", Name: "Rename"},
	{Pkg: "os", Name: "Mkdir"},
	{Pkg: "os", Name: "MkdirAll"},
	{Pkg: "os", Name: "MkdirTemp"},
	{Pkg: "os", Name: "Symlink"},
	{Pkg: "os", Name: "Link"},
	{Pkg: "os", Name: "Chmod"},
	{Pkg: "os", Name: "Chown"},
	{Pkg: "os", Name: "Lchown"},
	{Pkg: "os", Name: "Chtimes"},
	{Pkg: "os", Name: "Truncate"},
	{Pkg: "os", Name: "ReadDir"},
}

var agentDoors = []invariants.Invariant{{
	// Agent code launches through confined launch plans, reaches the network
	// through outboundhttp and holds credentials only through scoped services.
	Name:  "agent-effects-through-their-doors",
	Claim: "Agent code launches through confined launch plans, reaches the network through outboundhttp and holds credentials only through scoped services.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/exec", "HostLaunch"),
		invariants.Func("internal/gitexec", "WithHostPurpose"),
		invariants.Package("internal/outboundhttp"),
	},
	Exempt: []invariants.Exemption{{
		Call: "check", Finding: "violation", Key: "internal/webresearch/credentials.go",
		Reason: "reads the user's configured search provider key for the provider request the host makes",
	}},
	Check: func(r *invariants.Run) {
		credentials := []string{"github.com/lycaon/lycaon/internal/gitcredential", "github.com/lycaon/lycaon/internal/credentialstore"}
		for _, f := range r.GoFiles(invariants.Production, agentReachablePackages...) {
			var found []string
			for _, p := range credentials {
				if f.Imports(p) {
					found = append(found, "imports "+p)
				}
			}
			for _, p := range agentForbiddenPkgs {
				if f.DotImports(p) {
					found = append(found, "dot-imports "+p)
				}
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				found = append(found, "uses "+ref.Object.String())
			}, agentForbiddenTargets...)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if lit, ok := n.(*ast.CompositeLit); ok {
					if name := invariants.TypeName(lit.Type); name == "Client" || name == "Transport" || name == "Dialer" {
						if id, ok := r.Qualified(f, lit.Type); ok && slices.Contains(agentForbiddenBuilds[id.Pkg], id.Name) {
							found = append(found, "builds "+id.String())
						}
					}
				}
				return true
			})
			if len(found) == 0 || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
				continue
			}
			for _, use := range found {
				r.ReportAt(f.Syntax().Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s %s: launch through confined launch plans, reach the network through outboundhttp, "+
					"use credentials only through scoped services", f.Rel, use)
			}
		}
	},
}, {
	// Agent adapters read and change files through ProgramPaths, projectpaths
	// or fseffect instead of reopening a pathname.
	Name:    "agent-adapters-reach-files-through-the-door",
	Claim:   "Agent adapters read and change files through ProgramPaths, projectpaths or fseffect instead of reopening a pathname.",
	Anchors: []invariants.Anchor{invariants.Package("internal/fseffect"), invariants.Package("internal/tools/projectpaths")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/command_not_found.go:resolvableNeighbours", Reason: "lists PATH directories for command-not-found suggestions; names only, never project content"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/gitcmd/remove.go:(*fileMutation).pruneEmptyParents", Reason: "checks emptiness of directories inside the bound repository before the delete door removes them"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/sourceview/rejects.go:PathNotFound", Reason: "lists the parent of a resolved missing path for spelling suggestions"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, agentAdapterPackages...) {
			if f.DotImports("os") {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s dot-imports os", f.Rel)
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				site := f.Site(ref.Pos)
				id := invariants.ID{Call: "check", Finding: "violation", Key: site}
				if !r.Exempt(id) {
					r.ReportAt(ref.Pos, id, "%s uses os.%s: go through ProgramPaths, projectpaths or fseffect", site, ref.Object.Name)
				}
			}, rawFilesystemTargets...)
		}
	},
}}

const extpacksPkg = "github.com/lycaon/lycaon/internal/extpacks"

// deviceCatalogBoundaries read the device catalog: the ambient task roster and
// the workflow manifest registry are device-scoped and have no session to
// resolve a turn view from.
var deviceCatalogBoundaries = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/app/configuration/catalog.go", Reason: "device catalog composition"},
	{Call: "check", Finding: "violation", Key: "internal/app/build_server.go", Reason: "server composition"},
	{Call: "check", Finding: "violation", Key: "internal/app/workflows/build.go", Reason: "the device-scoped workflow registry"},
	{Call: "check", Finding: "violation", Key: "internal/app/execution/runtime.go", Reason: "the device-scoped execution runtime"},
	{Call: "check", Finding: "violation", Key: "internal/session/catalog/effective_catalog.go", Reason: "resolves a turn view from the device catalog"},
	{Call: "check", Finding: "violation", Key: "internal/session/profiles/effective_skills.go", Reason: "the ambient task roster"},
	{Call: "check", Finding: "violation", Key: "internal/session/catalog/catalog_view.go", Reason: "builds the turn view"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/definition/manifest.go", Reason: "the workflow manifest registry"},
}

var catalogReach = []invariants.Invariant{{
	// Below the device boundaries, code reaches the catalog through a turn
	// View or WithCatalog.
	Name:    "extpacks-active-only-at-device-boundaries",
	Claim:   "Below the device boundaries, code reaches the catalog through a turn View or WithCatalog.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "Active")},
	Exempt:  deviceCatalogBoundaries,
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: extpacksPkg, Name: "Active"}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if invariants.Under(f, "internal/extpacks") {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "extpacks.Active() below the device boundaries; take a turn View")
				}
			}, target)
		}
	},
}, {
	// A catalog or view is an explicit parameter, never a context value.
	Name:    "no-context-carried-catalog-or-view",
	Claim:   "A catalog or view is an explicit parameter, never a context value.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/extpacks", "EffectiveCatalog"), invariants.Decl("internal/catalogview", "View")},
	Check: func(r *invariants.Run) {
		withValue := invariants.Identity{Pkg: "context", Name: "WithValue"}
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "context.WithValue used as a value; its arguments cannot be checked")
						return
					}
					call := ref.Node.(*ast.CallExpr)
					if len(call.Args) != 3 {
						return
					}
					if carriesCatalog(pkg.Info.TypeOf(call.Args[2])) {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "context carries a catalog or view; pass it as a parameter")
					}
				}, withValue)
			}
		}
	},
}}

func carriesCatalog(t types.Type) bool {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	path, name := named.Obj().Pkg().Path(), named.Obj().Name()
	return path == extpacksPkg && name == "EffectiveCatalog" || path == "github.com/lycaon/lycaon/internal/catalogview" && name == "View"
}

// extensionHandlerBanTargets are the subsystem's own steps; an extension
// handler submits one typed transaction intent and leaves them to it.
var extensionHandlerBanTargets = []invariants.Identity{
	{Pkg: extpacksPkg, Name: "PrepareInstall"},
	{Pkg: extpacksPkg, Name: "PrepareInstallMeta"},
	{Pkg: extpacksPkg, Name: "PrepareRemoval"},
	{Pkg: extpacksPkg, Name: "PrepareUpdate"},
	{Pkg: extpacksPkg, Name: "PrepareReload"},
	{Pkg: extpacksPkg, Name: "PrepareLockDesired"},
	{Pkg: extpacksPkg, Name: "ApplyMutationToState"},
	{Pkg: extpacksPkg, Name: "PrepareMetaMemberMutation"},
	{Pkg: extpacksPkg, Name: "EncodeDesired"},
	{Pkg: extpacksPkg, Name: "EncodeLock"},
	{Pkg: extpacksPkg, Name: "AcquireIntentLocks"},
	{Pkg: extpacksPkg, Recv: "EffectiveCatalog", Name: "WithOmitted"},
}

// packWalkTargets enumerate pack directories.
var packWalkTargets = []invariants.Identity{
	{Pkg: extpacksPkg, Name: "KindDirs"},
	{Pkg: extpacksPkg, Name: "DiscoverEffective"},
	{Pkg: extpacksPkg, Name: "DiscoverStock"},
	{Pkg: extpacksPkg, Name: "DiscoverStockContent"},
}

var extensionTransactions = []invariants.Invariant{{
	Name:    "extension-handlers-submit-one-intent",
	Claim:   "Extension handlers submit one intent.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/api/extensionadmin/extensions.go"), invariants.Func("internal/extpacks", "PrepareInstall"), invariants.Func("internal/extpacks", "AcquireIntentLocks")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/api/extensionadmin") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "extpacks.%s; submit the intent and let the extension subsystem prepare and commit", ref.Object.Name)
			}, extensionHandlerBanTargets...)
		}
	},
}, {
	// After resolve, loaders compile from the catalog's captured unit bytes,
	// so a catalog revision binds what they load.
	Name:    "pack-content-loaders-compile-from-catalog-bytes",
	Claim:   "After resolve, loaders compile from the catalog's captured unit bytes, so a catalog revision binds what they load.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "DiscoverStockContent"), invariants.Func("internal/extpacks", "KindDirs")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/prompts/bundled_layout.go", Reason: "reserved `_` template includes have no unit id"},
		{Call: "check", Finding: "violation", Key: "internal/prompts/persona_contract.go", Reason: "reserved persona-contract definition"},
		{Call: "check", Finding: "violation", Key: "internal/workflowvalidate/checks_closure.go", Reason: "author-ref existence probe"},
		{Call: "check", Finding: "violation", Key: "internal/website/customization.go", Reason: "documents the shipped stock workflows for the website; the engine loads nothing it produces"},
		{Call: "check", Finding: "violation", Key: "internal/website/sdk.go", Reason: "documents the shipped stock pack vocabularies for the website; the engine loads nothing it produces"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/extpacks") {
				continue
			}
			walks := false
			r.RefsTo(f, f.Syntax(), func(invariants.Reference) {
				walks = true
			}, packWalkTargets...)
			if walks && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
				r.ReportAt(f.Syntax().Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s walks pack directories after resolve; compile from catalog.LoadedUnitIDs and UnitContent", f.Rel)
			}
		}
	},
}}

const (
	sandboxPkg      = "github.com/lycaon/lycaon/internal/sandbox"
	toolcontractPkg = "github.com/lycaon/lycaon/internal/toolcontract"
)

var reachMarks = []string{"ReachCommandMutation", "ReachCommandExternalExec", "ReachCommandNetworkEgress"}

var promptReader = []invariants.Invariant{{
	// In internal/prompts only declaredToolProfiles loads tool profiles from disk.
	Name:  "prompts-load-tool-profiles-through-declared-profiles",
	Claim: "In internal/prompts only declaredToolProfiles loads tool profiles from disk.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/prompts", "declaredToolProfiles"),
		invariants.Func("internal/sandbox", "LoadToolProfiles"),
		invariants.Func("internal/sandbox", "LoadToolProfilesWithCatalog"),
	},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: sandboxPkg, Name: "LoadToolProfiles"},
			{Pkg: sandboxPkg, Name: "LoadToolProfilesWithCatalog"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/prompts") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Name.Name == "declaredToolProfiles" {
					return
				}
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "%s calls sandbox.%s; read through declaredToolProfiles", fn.Name.Name, ref.Object.Name)
				}, targets...)
			})
		}
	},
}, {
	// Session and execution packages receive a reader; they never build one.
	Name:    "session-execution-never-calls-declared-reader",
	Claim:   "Session and execution packages receive a reader; they never build one.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "DeclaredReader")},
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/prompts", Name: "DeclaredReader"}
		for _, f := range r.GoFiles(invariants.AnyGo, "internal/coordinator", "internal/session", "internal/app/sessions", "internal/toolexecution") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "calls DeclaredReader")
			}, target)
		}
	},
}, {
	// Reach marks are produced only by Reader.Held.
	Name:  "reach-marks-produced-by-reader-held",
	Claim: "Reach marks are produced only by Reader.Held.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "ReachMarks"),
		invariants.Decl("internal/toolcontract", "ReachCommandMutation"),
		invariants.Decl("internal/toolcontract", "ReachCommandExternalExec"),
		invariants.Decl("internal/toolcontract", "ReachCommandNetworkEgress"),
	},
	Check: func(r *invariants.Run) {
		reachMarksTarget := invariants.Identity{Pkg: toolcontractPkg, Name: "ReachMarks"}
		for _, f := range r.GoFiles(invariants.AnyGo, "internal", "cmd", "pkg", "test") {
			if invariants.Under(f, "internal/toolcontract", "internal/prompts") {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "references toolcontract.ReachMarks")
			}, reachMarksTarget)
			if f.IsTest {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, lhs := range assign.Lhs {
					if idx, ok := lhs.(*ast.IndexExpr); ok && isReachMark(r, f, idx.Index) {
						r.ReportAt(lhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lhs.Pos())}, "inserts a reach mark into a map")
					}
				}
				return true
			})
		}
	},
}}

func isReachMark(r *invariants.Run, f *invariants.GoFile, expr ast.Expr) bool {
	if sel, ok := ast.Unparen(expr).(*ast.SelectorExpr); ok {
		if !slices.Contains(reachMarks, sel.Sel.Name) {
			return false
		}
		if id, ok := r.Qualified(f, sel); ok {
			return id.Pkg == toolcontractPkg && slices.Contains(reachMarks, id.Name)
		}
		return false
	}
	id, ok := expr.(*ast.Ident)
	return ok && slices.Contains(reachMarks, id.Name)
}
