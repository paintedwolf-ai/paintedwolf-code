package forbiddencalls

import (
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"strconv"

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
	Name:  "private-git-effects",
	Claim: "Private Git commands keep the worker launch and leave file capture to the view.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/gitexec", "WithHostPurpose"),
		invariants.Func("internal/layeredfs/privategit", "prepareManagedViewOperation"),
		invariants.Decl("internal/layeredfs", "Core"),
	},
	Exempt: []invariants.Exemption{{
		Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/view_registry.go:prepareManagedViewOperation",
		Reason: "the host opens and retains private refs and index objects before and after the separate command launch",
	}, {
		Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/check_repo.go:(*checkRepo).run",
		Reason: "the host's own check of stored objects, refused under a worker launch, on a host without confinement",
	}},
	Check: func(r *invariants.Run) {
		const fs = "internal/layeredfs"
		core := r.TypedPackage(fs).Types.Scope().Lookup("Core")
		methods := types.NewMethodSet(types.NewPointer(core.Type()))
		var forbidden []invariants.Identity
		for method := range methods.Len() {
			name := methods.At(method).Obj().Name()
			switch name {
			case "BeginCheckpointBarrier", "EndCheckpointBarrier", "ViewID", "RegisterLowerProvider", "RegisterSeedBase":
				continue
			}
			forbidden = append(forbidden, invariants.Identity{Pkg: r.Go().Module + "/" + fs, Recv: "Core", Name: name})
		}
		for _, f := range r.GoFiles(invariants.Production, fs+"/privategit") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				id := invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}
				if ref.Use != invariants.RefCall || !r.Exempt(id) {
					r.ReportAt(ref.Pos, id, "private Git commands must keep the worker launch")
				}
			}, invariants.Identity{Pkg: r.Go().Module + "/internal/gitexec", Name: "WithHostPurpose"})
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "private Git must leave worker file capture to the view")
			}, forbidden...)
		}
	},
}, {
	Name:  "agent-effects-through-their-doors",
	Claim: "Agent code launches through confined launch plans, reaches the network through outboundhttp and holds credentials only through scoped services.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/exec", "HostLaunch"),
		invariants.Func("internal/gitexec", "WithHostPurpose"),
		invariants.Package("internal/outboundhttp"),
	},
	Exempt: []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/webresearch/credentials.go:github.com/lycaon/lycaon/internal/credentialstore",
		Reason: "reads the user's configured search provider key for the provider request the host makes",
	}},
	Check: func(r *invariants.Run) {
		credentials := []string{"github.com/lycaon/lycaon/internal/gitcredential", "github.com/lycaon/lycaon/internal/credentialstore"}
		for _, f := range r.GoFiles(invariants.Production, agentReachablePackages...) {
			for _, imp := range f.Syntax().Imports {
				pkg, err := strconv.Unquote(imp.Path.Value)
				r.Must(err)
				if slices.Contains(credentials, pkg) {
					r.ReportAt(imp.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + pkg}, "imports %s; use credentials only through scoped services", pkg)
				}
				if imp.Name != nil && imp.Name.Name == "." && slices.Contains(agentForbiddenPkgs, pkg) {
					r.ReportAt(imp.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(imp.Pos())}, "dot-imports %s", pkg)
				}
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "uses %s; launch through confined launch plans and reach the network through outboundhttp", ref.Object.String())
			}, agentForbiddenTargets...)
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if lit, ok := n.(*ast.CompositeLit); ok {
					if name := invariants.TypeName(lit.Type); name == "Client" || name == "Transport" || name == "Dialer" {
						if id, ok := r.Qualified(f, lit.Type); ok && slices.Contains(agentForbiddenBuilds[id.Pkg], id.Name) {
							r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "builds %s; use outboundhttp", id.String())
						}
					}
				}
				return true
			})
		}
	},
}, {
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
			for _, imp := range f.Syntax().Imports {
				if imp.Name != nil && imp.Name.Name == "." {
					if name, ok := invariants.LiteralString(imp.Path); ok && name == "os" {
						r.ReportAt(imp.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(imp.Pos())}, "dot-imports os")
					}
				}
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "uses os.%s; go through ProgramPaths, projectpaths or fseffect", ref.Object.Name)
			}, rawFilesystemTargets...)
		}
	},
}}

const extpacksPkg = "github.com/lycaon/lycaon/internal/extpacks"

// deviceCatalogBoundaries read the device catalog: the ambient task roster and
// the workflow manifest registry are device-scoped and have no session to
// resolve a turn view from.
var deviceCatalogBoundaries = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/extpacks/active.go", Reason: "CatalogForConsumers resolves the device catalog"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/extpacks.go", Reason: "DiscoverStock uses the active device catalog for authoring tools"},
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
	Name:    "extpacks-active-only-at-device-boundaries",
	Claim:   "Below the device boundaries, code reaches the catalog through a turn View or WithCatalog.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "Active")},
	Exempt:  deviceCatalogBoundaries,
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: extpacksPkg, Name: "Active"}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "extpacks.Active() below the device boundaries; take a turn View")
			}, target)
		}
	},
}, {
	Name:    "no-context-carried-catalog-or-view",
	Claim:   "A catalog or view is an explicit parameter, never a context value.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/extpacks", "EffectiveCatalog"), invariants.Decl("internal/catalogview", "View")},
	Check: func(r *invariants.Run) {
		withValue := invariants.Identity{Pkg: "context", Name: "WithValue"}
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.CallsTo(f, syntax[i], invariants.ReportUse("context.WithValue used as a value, its arguments cannot be checked"), func(call *ast.CallExpr, _ invariants.Identity) {
					if len(call.Args) != 3 {
						return
					}
					if carriesCatalog(pkg.Info.TypeOf(call.Args[2])) {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "context carries a catalog or view; pass it as a parameter")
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

// extensionReads are the extpacks functions a handler may use. Every other one
// may prepare, write or activate, which the extension subsystem does itself.
var extensionReads = extensionReadExemptions(map[string]string{
	"ApplyMetaValidate":                "fills in a validation report",
	"AttachMetaPackIDs":                "names the suites of each pack in a response",
	"BuildMetaPackSummaries":           "describes installed suites",
	"CheckUpdate":                      "resolves a candidate and changes no cache, intent or lock",
	"DeclinedSet":                      "reads declined packs from the desired state",
	"DesiredStamp":                     "identifies the intent files of a cached view",
	"DeviceDesiredPath":                "names the device intent file",
	"DiscoverMetaPacks":                "lists installed suites",
	"EmptyDesired":                     "is the state without choices",
	"EmptySuggestion":                  "is a project without suggestions",
	"HasErrorDiagnostic":               "reads diagnostics",
	"KindRootForUnitID":                "reads the kind from a unit id",
	"LoadDeviceProfile":                "reads a profile of an installed pack",
	"LoadMergedDesired":                "reads the desired state",
	"LoadSuggestionFile":               "reads a project's suggestions",
	"MetaPackCacheStamp":               "identifies the installed suites of a cached view",
	"ProjectDesiredPath":               "names the project intent file",
	"ProjectDesiredWithheldDiagnostic": "reports project choices that are not applied",
	"ProjectDisableAllowed":            "reads the scope of a unit kind",
	"ProviderScoped":                   "reads the naming of a unit kind",
	"ResolveCatalog":                   "builds a catalog value and activates nothing",
	"SeverityForCode":                  "reads the severity of a diagnostic",
	"SuggestionRevision":               "identifies the suggestions a decision is bound to",
	"ValidatePackID":                   "checks a pack id from a request",
})

func extensionReadExemptions(reads map[string]string) []invariants.Exemption {
	var out []invariants.Exemption
	for _, name := range slices.Sorted(maps.Keys(reads)) {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: "extpacks." + name, Reason: reads[name]})
	}
	return out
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
	Claim:   "Extension handlers submit one intent so related writes settle together.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/api/extensionadmin/extensions.go"), invariants.Func("internal/extpacks", "PrepareInstall"), invariants.Func("internal/extpacks", "AcquireIntentLocks")},
	Exempt:  extensionReads,
	Check: func(r *invariants.Run) {
		// Asking for each declared function ties an exemption to its
		// declaration, not to a handler that happens to use it.
		reads := map[string]bool{}
		scope := r.TypedPackage("internal/extpacks").Types.Scope()
		for _, name := range scope.Names() {
			if _, ok := scope.Lookup(name).(*types.Func); ok && r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: "extpacks." + name}) {
				reads[name] = true
			}
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/api/extensionadmin") {
			report := func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "extpacks.%s; submit the intent and let the extension subsystem prepare and commit, or exempt a function that only reads", ref.Object.Name)
			}
			r.PackageRefs(f, f.Syntax(), extpacksPkg, func(ref invariants.Reference) {
				if ref.ObjKind == invariants.ObjFunc && !reads[ref.Object.Name] {
					report(ref)
				}
			})
			r.RefsTo(f, f.Syntax(), report, invariants.Identity{Pkg: extpacksPkg, Recv: "EffectiveCatalog", Name: "WithOmitted"})
		}
	},
}, {
	Name:    "pack-content-loaders-compile-from-catalog-bytes",
	Claim:   "After resolve, loaders compile from the catalog's captured unit bytes, so a catalog revision binds what they load.",
	Anchors: []invariants.Anchor{invariants.Func("internal/extpacks", "DiscoverStockContent"), invariants.Func("internal/extpacks", "KindDirs")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/extpacks/discover_all.go", Reason: "assembles candidate content before resolve"},
		{Call: "check", Finding: "violation", Key: "internal/extpacks/discover_state.go", Reason: "builds the candidate from device state"},
		{Call: "check", Finding: "violation", Key: "internal/extpacks/load.go", Reason: "resolves the stock catalog from bundled content"},
		{Call: "check", Finding: "violation", Key: "internal/extpacks/package_transaction.go", Reason: "looks up a stock version while preparing the package transaction"},
		{Call: "check", Finding: "violation", Key: "internal/extpacks/release_resolver.go", Reason: "checks stock requirements during resolution"},
		{Call: "check", Finding: "violation", Key: "internal/prompts/bundled_layout.go", Reason: "reserved `_` template includes have no unit id"},
		{Call: "check", Finding: "violation", Key: "internal/prompts/persona_contract.go", Reason: "reserved persona-contract definition"},
		{Call: "check", Finding: "violation", Key: "internal/workflowvalidate/checks_closure.go", Reason: "author-ref existence probe"},
		{Call: "check", Finding: "violation", Key: "internal/website/customization.go", Reason: "documents the shipped stock workflows for the website; the engine loads nothing it produces"},
		{Call: "check", Finding: "violation", Key: "internal/website/sdk.go", Reason: "documents the shipped stock pack vocabularies for the website; the engine loads nothing it produces"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "walks pack directories after resolve; compile from catalog.LoadedUnitIDs and UnitContent")
			}, packWalkTargets...)
		}
	},
}}

const (
	sandboxPkg      = "github.com/lycaon/lycaon/internal/sandbox"
	toolcontractPkg = "github.com/lycaon/lycaon/internal/toolcontract"
)

var reachMarks = []string{"ReachCommandMutation", "ReachCommandExternalExec", "ReachCommandNetworkEgress"}

var promptReader = []invariants.Invariant{{
	Name:  "prompts-load-tool-profiles-through-declared-profiles",
	Claim: "In internal/prompts only declaredToolProfiles loads tool profiles from disk.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/prompts", "declaredToolProfiles"),
		invariants.Func("internal/sandbox", "LoadToolProfiles"),
		invariants.Func("internal/sandbox", "LoadToolProfilesWithCatalog"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/prompts/reader_facts.go:declaredToolProfiles", Reason: "loads the declared profiles for the prompt reader"},
	},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: sandboxPkg, Name: "LoadToolProfiles"},
			{Pkg: sandboxPkg, Name: "LoadToolProfilesWithCatalog"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/prompts") {
			f.Funcs(func(fn *ast.FuncDecl) {
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s calls sandbox.%s; read through declaredToolProfiles", fn.Name.Name, ref.Object.Name)
				}, targets...)
			})
		}
	},
}, {
	Name:    "session-execution-never-calls-declared-reader",
	Claim:   "Session and execution packages receive a reader; they never build one.",
	Anchors: []invariants.Anchor{invariants.Func("internal/prompts", "DeclaredReader")},
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/prompts", Name: "DeclaredReader"}
		for _, f := range r.GoFiles(invariants.AnyGo, "internal/coordinator", "internal/session", "internal/app/sessions", "internal/toolexecution") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "calls DeclaredReader; take the reader as an argument")
			}, target)
		}
	},
}, {
	Name:  "reach-marks-produced-by-reader-held",
	Claim: "Reach marks are produced only by Reader.Held.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/toolcontract", "ReachMarks"),
		invariants.Decl("internal/toolcontract", "ReachCommandMutation"),
		invariants.Decl("internal/toolcontract", "ReachCommandExternalExec"),
		invariants.Decl("internal/toolcontract", "ReachCommandNetworkEgress"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/prompts/reader.go:readerProfileHeldSet", Reason: "composes the command marks in the held tool set"},
		{Call: "check", Finding: "violation", Key: "internal/toolcontract/command_reach.go:ReachMarks", Reason: "defines the mark set shared with the prompt reader"},
		{Call: "check", Finding: "violation", Key: "internal/toolcontract/command_effects_test.go:TestReachMarksRoundTripTheEffectSet", Reason: "checks the marks against HeldCommandEffects, the inverse that this package defines, for every effect set"},
	},
	Check: func(r *invariants.Run) {
		reachMarksTarget := invariants.Identity{Pkg: toolcontractPkg, Name: "ReachMarks"}
		for _, f := range r.GoFiles(invariants.AnyGo, "internal", "cmd", "pkg", "test") {
			if f.IsTest && !canName(f, toolcontractPkg) {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "references toolcontract.ReachMarks; take the held set from Reader.Held")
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
						r.ReportAt(lhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lhs.Pos())}, "inserts a reach mark into a map; take the held set from Reader.Held")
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
