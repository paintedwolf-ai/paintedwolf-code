package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var writeDoor = []invariants.Invariant{{
	// Durable writes go through internal/fseffect, which stages a whole
	// replacement and commits it atomically.
	Name:    "durable-writes-go-through-one-door",
	Claim:   "Durable writes go through internal/fseffect, which stages a whole replacement and commits it atomically.",
	Anchors: []invariants.Anchor{invariants.Package("internal/fseffect")},
	Exempt:  doorExemptions,
	Check: func(r *invariants.Run) {
		writeTargets := []invariants.Identity{
			{Pkg: "os", Name: "Rename"},
			{Pkg: "os", Name: "WriteFile"},
			{Pkg: "os", Name: "Create"},
			{Pkg: "os", Name: "OpenFile"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config") {
			if isDoorTestSupport(f) || invariants.Under(f, "internal/fseffect") {
				continue
			}
			var found []token.Pos
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Object.Name == "OpenFile" {
					if ref.Use == invariants.RefCall && !openFileWrites(r, f, ref.Node.(*ast.CallExpr)) {
						return
					}
				}
				found = append(found, ref.Pos)
			}, writeTargets...)
			if len(found) == 0 || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
				continue
			}
			for _, pos := range found {
				r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "durable write outside internal/fseffect; route it through the door or record the property the door cannot express")
			}
		}
	},
}}

// openFileWrites reports OpenFile flags that permit a write.
func openFileWrites(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr) bool {
	if len(call.Args) < 2 {
		return false
	}
	writeFlags := []invariants.Identity{
		{Pkg: "os", Name: "O_WRONLY"},
		{Pkg: "os", Name: "O_RDWR"},
		{Pkg: "os", Name: "O_CREATE"},
		{Pkg: "os", Name: "O_TRUNC"},
		{Pkg: "os", Name: "O_APPEND"},
	}
	writes := false
	r.RefsTo(f, call.Args[1], func(invariants.Reference) {
		writes = true
	}, writeFlags...)
	return writes
}

// isDoorTestSupport identifies fixture writers whose scratch trees are discarded.
func isDoorTestSupport(f *invariants.GoFile) bool {
	return strings.HasPrefix(f.Rel, "cmd/codegen-") || strings.HasSuffix(f.Rel, "_testsupport.go") ||
		invariants.Under(f, "internal/testutil", "internal/api/contractfixture", "internal/testbaseline", "internal/testvolume")
}

// doorExemptions are writes whose lifetime lies outside a replacement transaction,
// each with the property the door cannot express.
var doorExemptions = []invariants.Exemption{

	{Call: "check", Finding: "violation", Key: "internal/fileclone/probe.go", Reason: "O_EXCL volume-capability probe in a private temporary directory; its fsynced input and clone are removed before return, never published as durable content"},
	{Call: "check", Finding: "violation", Key: "internal/scan/installed/verify.go", Reason: "ephemeral installed-scanner fixtures in an owned temporary directory removed before return"},
	// Content-addressed stores determine the destination after streaming.
	{Call: "check", Finding: "violation", Key: "internal/sourceblob/store.go", Reason: "stream-then-name: the object's destination is its digest"},

	// Directory transactions promote and roll back whole trees.
	{Call: "check", Finding: "violation", Key: "internal/editoroutbox/capture.go", Reason: "streams published frames into the backup caller's private staging tree before whole-tree publication"},
	{Call: "check", Finding: "violation", Key: "internal/detectionpack/import.go", Reason: "directory promotion with rollback of the replaced pack tree"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/meta_install.go", Reason: "directory promotion with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/meta_transaction.go", Reason: "recoverable directory promotion with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/package_transaction.go", Reason: "directory promotion of a staged package tree"},
	{Call: "check", Finding: "violation", Key: "internal/packagegeneration/materialize.go", Reason: "directory promotion of a verified package generation tree"},
	{Call: "check", Finding: "violation", Key: "internal/project/promotion_engine.go", Reason: "reservation-based promotion: renames are the transaction, not a write"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_git.go", Reason: "builds a private Git directory in staging and promotes it whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/salvage.go", Reason: "directory promotion of a completely salvaged quarantine tree"},

	// An external writer creates this staging file.
	{Call: "check", Finding: "violation", Key: "internal/db/store_schema.go", Reason: "SQLite VACUUM INTO writes the staged snapshot; the door uses its staging file"},

	// Developer tooling writes user-named export files outside any managed tree.
	{Call: "check", Finding: "violation", Key: "cmd/lycaon-debug/decide.go", Reason: "offline training exports to a path the developer names; nothing durable in the config tree"},
	{Call: "check", Finding: "violation", Key: "internal/scalefixture/tree.go", Reason: "disposable scale and benchmark fixture trees in a directory the caller owns; half a million files need no per-file durability"},

	// The door stages a whole replacement; it cannot express an append.
	{Call: "check", Finding: "violation", Key: "internal/debugretention/writer.go", Reason: "bounded append stream truncates in place at a configured diagnostic cap"},
	{Call: "check", Finding: "violation", Key: "internal/inspector/jsonl_store.go", Reason: "append-only evidence journal"},

	// O_EXCL reports collisions without replacing existing bytes.
	{Call: "check", Finding: "violation", Key: "cmd/pw-vault-identity/store.go", Reason: "O_EXCL staging file published with link(2), so a stored identity is never replaced"},
	{Call: "check", Finding: "violation", Key: "internal/api/owner_only_posix.go", Reason: "O_EXCL create so the 0600 mode is in force before any byte lands"},
	{Call: "check", Finding: "violation", Key: "internal/api/owner_only_windows.go", Reason: "owner-only ACL applied to a freshly created manifest"},
	{Call: "check", Finding: "violation", Key: "internal/db/rebuild_copy.go", Reason: "O_EXCL staging database created with 0600 mode before SQLite populates and fseffect exchanges it"},
	{Call: "check", Finding: "violation", Key: "internal/db/store_mode_unix.go", Reason: "in-place O_CREATE|O_NOFOLLOW|O_NONBLOCK 0600 pre-open preserving existing SQLite inode and lock identity with no data mutation"},
	{Call: "check", Finding: "violation", Key: "internal/db/store_mode_other.go", Reason: "in-place O_CREATE 0600 pre-open preserving existing SQLite inode and lock identity with no data mutation"},
	{Call: "check", Finding: "violation", Key: "internal/filelock/filelock.go", Reason: "lock file opened for the flock it carries, not for its contents"},
	{Call: "check", Finding: "violation", Key: "internal/launchguard/stage_linux.go", Reason: "/dev/null opened read-write for the detached broker agent's standard streams"},
	{Call: "check", Finding: "violation", Key: "internal/packagegeneration/lifetime.go", Reason: "lock file opened for the flock it carries, not for its contents"},
	{Call: "check", Finding: "violation", Key: "internal/fileclone/clone_linux.go", Reason: "O_EXCL destination for a reflink clone; the ioctl replaces the write"},
	{Call: "check", Finding: "violation", Key: "internal/indexwatch/indexwatch.go", Reason: "O_EXCL destination while copying index file"},
	{Call: "check", Finding: "violation", Key: "internal/promptattach/docext/worker.go", Reason: "O_EXCL request file handed to a one-shot extraction worker"},
	{Call: "check", Finding: "violation", Key: "internal/scan/drivers/bundled/opengrep_io.go", Reason: "O_EXCL report path inside a scan run directory removed on cleanup"},
	{Call: "check", Finding: "violation", Key: "internal/sourcesnapshot/materialize_entry.go", Reason: "O_EXCL files in a private disposable scan tree; no replacement or durable publication"},

	// Probes write only inside a private temporary directory they remove before return.
	{Call: "check", Finding: "violation", Key: "internal/confine/denialprobe/denialprobe.go", Reason: "the attempt is the measurement: the kernel's answer is the result, and it removes what it creates"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/viewconfine/viewconfine.go", Reason: "canary in a private proof directory removed with it"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/fuselinux/fuselinux.go", Reason: "capability probe confined to a private temporary view"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/lifecycle.go", Reason: "capability probe confined to a private temporary view"},

	// A worker's private repository is its own: nothing reads it as durable state until initialization
	// reports it ready, and a retained object's destination is its digest.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_repo.go", Reason: "promotes a fully captured private Git staging directory whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/materialized_seed.go", Reason: "installs a seed's fully built private Git directory whole, before the view is published"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go", Reason: "opens a private Git metadata file for the view's own serving handle"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store.go", Reason: "first-open marker of a new object store; no prior content exists"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_gc.go", Reason: "stream-then-name: a retained object's destination is its digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/check_repo.go", Reason: "fills a check repository removed after use, then moves the verified packs Git named by their digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/worker_objects.go", Reason: "O_EXCL copies in a private check repository removed on cleanup; nothing durable is written here"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/checkpoint/git_publish.go", Reason: "names a verified pack by its digest"},
	{Call: "check", Finding: "violation", Key: "internal/gitrepo/metadata.go", Reason: "fills a scratch bare repository its caller removes after use"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/nfsdarwin/nfsdarwin.go", Reason: "capability probe confined to a private temporary view"},

	// A view's engine performs its worker's own file operations: each is the worker's syscall, which a
	// replacement cannot express.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/backing_unix.go", Reason: "opens a view's backing file for the worker's own reads and writes"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/handles_node.go", Reason: "creates the file a worker's open asked for"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/rename_readdir.go", Reason: "performs the rename a worker asked for inside its private Git directory"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/git_sync.go", Reason: "writes a worker's edit through to its private Git directory"},

	// A test names the pause marker in its own temporary directory and removes it to resume.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/flushhelper/flushhelper.go", Reason: "a test's pause marker holding the helper's PID"},

	// Worker branches are unpublished until snapshot completion names them complete.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_git_helpers.go", Reason: "fills a private Git staging directory its caller promotes whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_content.go", Reason: "O_EXCL file in an unpublished worker tree; SnapshotComplete publishes the assembled tree"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_lower.go", Reason: "applies a parent layer to an unpublished worker tree; SnapshotComplete publishes the assembled tree"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/reconstruct.go", Reason: "reconstructs an unpublished branch under its provision lock; SnapshotComplete publishes it"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/stacked.go", Reason: "reconstructs an unpublished branch under its provision lock; SnapshotComplete publishes it"},

	// Copies into a staging tree the caller promotes or discards whole.
	{Call: "check", Finding: "violation", Key: "internal/backup/stage.go", Reason: "streams into an exclusive staging tree the caller promotes"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/install.go", Reason: "copies a source tree into staging before package_transaction promotes it"},
	{Call: "check", Finding: "violation", Key: "internal/workspacebaseline/materialize.go", Reason: "rebuilds an unpublished branch under its provision lock; SnapshotComplete publishes the assembled tree"},

	// Desktop trash relocations and spec metadata outside workspace transactions.
	{Call: "check", Finding: "violation", Key: "internal/desktoptrash/trash_linux.go", Reason: "implements FreeDesktop Trash specification by writing .trashinfo and relocating to files directory"},

	// These paths have no prior content to preserve.
	{Call: "check", Finding: "violation", Key: "internal/browserengine/provision.go", Reason: "copies a downloaded browser tree into a fresh provisioning directory, then publishes a completion marker"},
	{Call: "check", Finding: "violation", Key: "internal/decide/bialy/provision.go", Reason: "renames each digest-verified checkpoint file into its model directory, then publishes a completion marker"},
	{Call: "check", Finding: "violation", Key: "internal/hostlock/hostlock.go", Reason: "advisory pid stamp written under the lock it names; best-effort by design"},
	{Call: "check", Finding: "violation", Key: "cmd/lycaon-perf/fixtures.go", Reason: "generated disposable benchmark tree under a fresh scratch root; no durable or prior content exists"},
	{Call: "check", Finding: "violation", Key: "internal/testdbfixture/open.go", Reason: "clones cached database template into disposable test fixture path"},

	// Maintenance commands write generated checkout artifacts.
	{Call: "check", Finding: "violation", Key: "internal/approvalregistry/registry.go", Reason: "generated registry artifact written by ./task codegen:approval-explanations"},
	{Call: "check", Finding: "violation", Key: "internal/oar/integrity.go", Reason: "generated guidance registry written by ./task codegen:guidance-registry"},
	{Call: "check", Finding: "violation", Key: "internal/website/output.go", Reason: "generated site data written into the website checkout by its sync script"},

	// CLI output failures are returned to the operator.
	{Call: "check", Finding: "violation", Key: "cmd/lycaon-debug/eval_tool_usage.go", Reason: "operator-selected report path"},
	{Call: "check", Finding: "violation", Key: "cmd/lycaon/completion.go", Reason: "shell completion script written to an operator-selected path"},
	{Call: "check", Finding: "violation", Key: "cmd/lycaon/extensions_theme.go", Reason: "theme export written to an operator-selected path"},
	{Call: "check", Finding: "violation", Key: "cmd/decide-rerank/eval.go", Reason: "evaluation report written to an operator-selected path"},
	{Call: "check", Finding: "violation", Key: "cmd/decide-rerank/units.go", Reason: "training units written to an operator-selected path"},
}

// runVarsHome is the vars primitive's own file.
const runVarsHome = "internal/workflow/runstate/variables.go"

// runVarsCallerHoldsLock participates in a wider caller-managed critical section.
const runVarsCallerHoldsLock = "stampLocked"

var runVars = []invariants.Invariant{{
	// Scaffold vars are written only by the primitive, which loads the run
	// under its lock immediately before the compare-and-set.
	Name:    "run-vars-written-by-the-primitive",
	Claim:   "Scaffold vars are written only by the primitive, which loads the run under its lock immediately before the compare-and-set.",
	Anchors: []invariants.Anchor{invariants.GoPath(runVarsHome), invariants.Func("internal/workflow/runstate", "Variables."+runVarsCallerHoldsLock)},
	Exempt: []invariants.Exemption{{
		Call: "check", Finding: "violation", Key: "internal/workflow/approval_service.go",
		Reason: "CommitBlueprintApproval commits vars and the approval record together; its writers keep the fresh-load shape",
	}},
	Check: func(r *invariants.Run) {
		home := false
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			writers := runVarsWritingFuncs(f.Syntax())
			if len(writers) > 0 && r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
				for _, offence := range runVarsFreshLoadOffences(f.Rel, writers) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s", offence)
				}
				continue
			}
			if f.Rel == runVarsHome {
				home = len(writers) > 0
				for _, offence := range runVarsFreshLoadOffences(f.Rel, writers) {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s", offence)
				}
				continue
			}
			for _, w := range writers {
				r.ReportAt(w.decl.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(w.decl.Pos())}, "%s writes vars outside %s", w.name, runVarsHome)
			}
		}
		if !home {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s commits no vars", runVarsHome)
		}
	},
}, {
	// A writer that accepts a run could commit against a stale revision; it
	// takes a RunVarsMutation instead.
	Name:    "run-vars-primitive-takes-no-run",
	Claim:   "A writer that accepts a run could commit against a stale revision; it takes a RunVarsMutation instead.",
	Anchors: []invariants.Anchor{invariants.GoPath(runVarsHome)},
	Check: func(r *invariants.Run) {
		f := r.GoFile(runVarsHome)
		f.Funcs(func(fn *ast.FuncDecl) {
			for _, param := range fn.Type.Params.List {
				if star, ok := param.Type.(*ast.StarExpr); ok && invariants.TypeName(star.X) == "WorkflowRun" {
					r.ReportAt(param.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(param.Pos())}, "%s accepts a caller-supplied run", fn.Name.Name)
				}
			}
		})
	},
}}

type runVarsWriter struct {
	name      string
	decl      *ast.FuncDecl
	writePos  token.Pos
	loadPos   token.Pos
	lockPos   token.Pos
	hasLoad   bool
	hasLock   bool
	readsVars bool
}

// runVarsWritingFuncs returns each function that commits the vars row, with the
// positions of its lock, its run load, and its write.
func runVarsWritingFuncs(file *ast.File) []runVarsWriter {
	var out []runVarsWriter
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		w := runVarsWriter{name: fn.Name.Name, decl: fn}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "UpdateVars", "CommitBlueprintApproval":
				if !w.writePos.IsValid() {
					w.writePos = sel.Pos()
				}
			case "loadRun", "ActiveBySession", "Get":
				if !w.hasLoad {
					w.hasLoad, w.loadPos = true, sel.Pos()
				}
			case "Lock":
				if !w.hasLock {
					w.hasLock, w.lockPos = true, sel.Pos()
				}
			case "GetScaffoldVars":
				w.readsVars = true
			}
			return true
		})
		if w.writePos.IsValid() {
			out = append(out, w)
		}
	}
	return out
}

// runVarsFreshLoadOffences reports a writer whose CAS could carry a revision
// read before its critical section began.
func runVarsFreshLoadOffences(rel string, writers []runVarsWriter) []string {
	var out []string
	for _, w := range writers {
		if !w.hasLoad {
			out = append(out, fmt.Sprintf("%s: %s commits vars without loading the run in the same function",
				rel, w.name))
			continue
		}
		if w.loadPos > w.writePos {
			out = append(out, fmt.Sprintf("%s: %s loads the run after committing vars", rel, w.name))
			continue
		}
		if w.name == runVarsCallerHoldsLock {
			// The caller holds the lock; this function loads the run.
			continue
		}
		if !w.hasLock {
			out = append(out, fmt.Sprintf("%s: %s commits vars without lockRunVars", rel, w.name))
			continue
		}
		if w.lockPos > w.loadPos {
			out = append(out, fmt.Sprintf("%s: %s loads the run before taking lockRunVars — "+
				"the compare-and-set would carry a pre-lock revision", rel, w.name))
		}
	}
	return out
}
