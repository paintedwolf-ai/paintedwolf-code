package forbiddencalls

import (
	"go/ast"
	"go/token"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var writeDoor = []invariants.Invariant{{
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
			var found []token.Pos
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Object.Name == "OpenFile" {
					if ref.Use == invariants.RefCall && !openFileWrites(r, f, ref.Node.(*ast.CallExpr)) {
						return
					}
				}
				found = append(found, ref.Pos)
			}, writeTargets...)
			for _, pos := range found {
				r.ReportAt(pos, f.Rel, "durable write outside internal/fseffect; route it through the door or record the property the door cannot express")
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

// doorExemptions are writes whose lifetime lies outside a replacement transaction,
// each with the property the door cannot express.
var doorExemptions = []invariants.Exemption{
	{Key: "cmd/codegen-client-notices/main.go", Reason: "generates TypeScript client notices in the checkout"},
	{Key: "cmd/codegen-contribution-facts/main.go", Reason: "generates contribution facts in the checkout"},
	{Key: "cmd/codegen-contribution-inventory/main.go", Reason: "generates contribution inventory in the checkout"},
	{Key: "cmd/codegen-credential-names/main.go", Reason: "generates credential variable names in the checkout"},
	{Key: "cmd/codegen-den-fonts/main.go", Reason: "generates bundled Den font declarations in the checkout"},
	{Key: "cmd/codegen-dependency-inventory/main.go", Reason: "generates dependency inventory in the checkout"},
	{Key: "cmd/codegen-dependency-inventory/nix_bun.go", Reason: "generates staged Bun input for Nix in the checkout"},
	{Key: "cmd/codegen-detection-packs/emit.go", Reason: "generates detection pack declarations in the checkout"},
	{Key: "cmd/codegen-guidance-registry/review_facts.go", Reason: "generates typed review facts in the checkout"},
	{Key: "cmd/codegen-host-markers/main.go", Reason: "generates TypeScript host markers in the checkout"},
	{Key: "cmd/codegen-native-tool-contracts/main.go", Reason: "generates native tool contracts in the checkout"},
	{Key: "cmd/codegen-operations/main.go", Reason: "generates operation declarations in the checkout"},
	{Key: "cmd/codegen-policy-codes/main.go", Reason: "generates policy code constants in the checkout"},
	{Key: "cmd/codegen-reader-facts/reader_facts_gen.go", Reason: "generates typed reader facts in the checkout"},
	{Key: "cmd/codegen-reader-facts/reader_free_gen.go", Reason: "generates the catalog of templates without reader facts in the checkout"},
	{Key: "cmd/codegen-record-relations/main.go", Reason: "generates the compiled record relations as a Go source file in the checkout"},
	{Key: "cmd/codegen-theme-tokens/main.go", Reason: "generates theme token definitions in the checkout"},
	{Key: "cmd/codegen-tool-command-equivalence/paths.go", Reason: "generates command equivalence mappings in the checkout"},
	{Key: "cmd/codegen-tool-presentation/main.go", Reason: "generates tool presentation definitions in the checkout"},
	{Key: "cmd/codegen-toolchain-catalog/main.go", Reason: "generates the toolchain catalog in the checkout"},
	{Key: "cmd/codegen-vocabulary-catalog/main.go", Reason: "generates vocabulary catalog in the checkout"},
	{Key: "cmd/codegen-web-research-catalog/main.go", Reason: "generates web research catalog in the checkout"},
	{Key: "cmd/codegen-wire-enums/main.go", Reason: "generates staged wire enum declarations in the checkout"},
	{Key: "cmd/codegen-worker-branch-tools/main.go", Reason: "generates worker branch tool definitions in the checkout"},

	{Key: "internal/fseffect/file_lock_unix.go", Reason: "opens a lock file to hold an advisory lock and writes no content"},

	{Key: "internal/api/contractfixture/editor_secrets_fixtures.go", Reason: "disposable test tree: editor source with secret markers"},
	{Key: "internal/api/contractfixture/extensions_fixtures.go", Reason: "disposable test tree: extension manifest"},
	{Key: "internal/api/contractfixture/findings_fixtures.go", Reason: "disposable test tree: Go source for findings"},
	{Key: "internal/api/contractfixture/git_repository_fixtures.go", Reason: "disposable test tree: repository seed files"},
	{Key: "internal/api/contractfixture/project_trust_fixtures.go", Reason: "disposable test tree: project trust inputs"},
	{Key: "internal/api/contractfixture/providers_fixtures.go", Reason: "disposable test tree: provider settings"},
	{Key: "internal/api/contractfixture/search_symbols_fixtures.go", Reason: "disposable test tree: symbol search inputs"},
	{Key: "internal/api/contractfixture/source_commit_history_fixtures.go", Reason: "disposable test tree: source revisions for history queries"},
	{Key: "internal/api/contractfixture/source_comparisons_fixtures.go", Reason: "disposable test tree: repository contents for diff comparisons"},
	{Key: "internal/api/contractfixture/source_content_fixtures.go", Reason: "disposable test tree: source bytes for content reads"},
	{Key: "internal/testbaseline/baseline.go", Reason: "disposable test tree: baseline fixture files"},
	{Key: "internal/testutil/extpackstest/fixtures.go", Reason: "disposable test tree: extension pack contents"},
	{Key: "internal/testutil/gittest/credentials.go", Reason: "disposable test tree: Git credential helper"},
	{Key: "internal/testutil/gittest/replaced_file_unix.go", Reason: "disposable test tree: file replacement fixture"},
	{Key: "internal/testutil/gittest/workdir.go", Reason: "disposable test tree: linked-storage workdir fixture"},
	{Key: "internal/testutil/localdatatest/markers.go", Reason: "disposable test tree: protected local data markers"},
	{Key: "internal/testutil/mappedfile/mappedfile.go", Reason: "disposable test tree: writable memory mapping backing file"},
	{Key: "internal/testutil/scantest/osv_export.go", Reason: "disposable test tree: OSV archive for the scanner"},
	{Key: "internal/testvolume/clone.go", Reason: "disposable test tree: exclusive destination of a volume clone"},

	{Key: "internal/fileclone/probe.go", Reason: "O_EXCL volume-capability probe in a private temporary directory; its fsynced input and clone are removed before return, never published as durable content"},
	{Key: "internal/git/index_lock.go", Reason: "Git .git/index.lock exclusive creation (Link/O_EXCL) and ModTime-preserving staged swap under the index lock"},
	{Key: "internal/scan/installed/verify.go", Reason: "ephemeral installed-scanner fixtures in an owned temporary directory removed before return"},
	// Content-addressed stores determine the destination after streaming.
	{Key: "internal/sourceblob/store.go", Reason: "stream-then-name: the object's destination is its digest"},

	// Directory transactions promote and roll back whole trees.
	{Key: "cmd/codegen-detection-packs/structured_cloud.go", Reason: "whole-directory exchange with backup and rollback of the replaced generated pack tree"},
	{Key: "internal/editoroutbox/capture.go", Reason: "streams published frames into the backup caller's private staging tree before whole-tree publication"},
	{Key: "internal/detectionpack/import.go", Reason: "directory promotion with rollback of the replaced pack tree"},
	{Key: "internal/extpacks/meta_install.go", Reason: "directory promotion with backup and rollback"},
	{Key: "internal/extpacks/meta_transaction.go", Reason: "recoverable directory promotion with backup and rollback"},
	{Key: "internal/extpacks/package_transaction.go", Reason: "directory promotion of a staged package tree"},
	{Key: "internal/packagegeneration/materialize.go", Reason: "directory promotion of a verified package generation tree"},
	{Key: "internal/project/promotion_engine.go", Reason: "reservation-based promotion: renames are the transaction, not a write"},
	{Key: "internal/layeredfs/adapter/eagercopy_git.go", Reason: "builds a private Git directory in staging and promotes it whole"},
	{Key: "internal/layeredfs/recovery/salvage.go", Reason: "directory promotion of a completely salvaged quarantine tree"},

	// An external writer creates this staging file.
	{Key: "internal/db/store_schema.go", Reason: "SQLite VACUUM INTO writes the staged snapshot; the door uses its staging file"},

	// Developer tooling writes user-named export files outside any managed tree.
	{Key: "cmd/lycaon-debug/decide.go", Reason: "offline training exports to a path the developer names; nothing durable in the config tree"},
	{Key: "internal/scalefixture/tree.go", Reason: "disposable scale and benchmark fixture trees in a directory the caller owns; half a million files need no per-file durability"},

	// The door stages a whole replacement; it cannot express an append.
	{Key: "internal/debugretention/writer.go", Reason: "bounded append stream truncates in place at a configured diagnostic cap"},
	{Key: "internal/inspector/jsonl_store.go", Reason: "append-only evidence journal"},

	// O_EXCL reports collisions without replacing existing bytes.
	{Key: "cmd/pw-vault-identity/store.go", Reason: "O_EXCL staging file published with link(2), so a stored identity is never replaced"},
	{Key: "internal/api/owner_only_posix.go", Reason: "O_EXCL create so the 0600 mode is in force before any byte lands"},
	{Key: "internal/api/owner_only_windows.go", Reason: "owner-only ACL applied to a freshly created manifest"},
	{Key: "internal/db/rebuild_copy.go", Reason: "O_EXCL staging database created with 0600 mode before SQLite populates and fseffect exchanges it"},
	{Key: "internal/db/store_mode_unix.go", Reason: "in-place O_CREATE|O_NOFOLLOW|O_NONBLOCK 0600 pre-open preserving existing SQLite inode and lock identity with no data mutation"},
	{Key: "internal/db/store_mode_other.go", Reason: "in-place O_CREATE 0600 pre-open preserving existing SQLite inode and lock identity with no data mutation"},
	{Key: "internal/eval/toolusage/suite_run.go", Reason: "O_EXCL report path claim refuses collisions without replacing an existing report"},
	{Key: "internal/filelock/filelock.go", Reason: "lock file opened for the flock it carries, not for its contents"},
	{Key: "internal/launchguard/stage_linux.go", Reason: "/dev/null opened read-write for the detached broker agent's standard streams"},
	{Key: "internal/packagegeneration/lifetime.go", Reason: "lock file opened for the flock it carries, not for its contents"},
	{Key: "internal/fileclone/clone_linux.go", Reason: "O_EXCL destination for a reflink clone; the ioctl replaces the write"},
	{Key: "internal/indexwatch/indexwatch.go", Reason: "O_EXCL destination while copying index file"},
	{Key: "internal/promptattach/docext/worker.go", Reason: "O_EXCL request file handed to a one-shot extraction worker"},
	{Key: "internal/scan/drivers/bundled/opengrep_io.go", Reason: "O_EXCL report path inside a scan run directory removed on cleanup"},
	{Key: "internal/sourcesnapshot/materialize_entry.go", Reason: "O_EXCL files in a private disposable scan tree; no replacement or durable publication"},

	// Probes write only inside a private temporary directory they remove before return.
	{Key: "internal/confine/denialprobe/denialprobe.go", Reason: "the attempt is the measurement: the kernel's answer is the result, and it removes what it creates"},
	{Key: "internal/layeredfs/adapter/viewconfine/viewconfine.go", Reason: "canary in a private proof directory removed with it"},
	{Key: "internal/layeredfs/adapter/fuselinux/fuselinux.go", Reason: "capability probe confined to a private temporary view"},
	{Key: "internal/layeredfs/adapter/lifecycle.go", Reason: "capability probe confined to a private temporary view"},

	// A worker's private repository is its own: nothing reads it as durable state until initialization
	// reports it ready, and a retained object's destination is its digest.
	{Key: "internal/layeredfs/privategit/init_repo.go", Reason: "promotes a fully captured private Git staging directory whole"},
	{Key: "internal/layeredfs/privategit/materialized_seed.go", Reason: "installs a seed's fully built private Git directory whole, before the view is published"},
	{Key: "internal/layeredfs/privategit/lower_provider.go", Reason: "opens a private Git metadata file for the view's own serving handle"},
	{Key: "internal/layeredfs/privategit/store.go", Reason: "first-open marker of a new object store; no prior content exists"},
	{Key: "internal/layeredfs/privategit/store_gc.go", Reason: "stream-then-name: a retained object's destination is its digest"},
	{Key: "internal/layeredfs/privategit/check_repo.go", Reason: "fills a check repository removed after use, then moves the verified packs Git named by their digest"},
	{Key: "internal/layeredfs/privategit/worker_objects.go", Reason: "O_EXCL copies in a private check repository removed on cleanup; nothing durable is written here"},
	{Key: "internal/layeredfs/checkpoint/git_publish.go", Reason: "names a verified pack by its digest"},
	{Key: "internal/gitrepo/metadata.go", Reason: "fills a scratch bare repository its caller removes after use"},
	{Key: "internal/layeredfs/adapter/nfsdarwin/nfsdarwin.go", Reason: "capability probe confined to a private temporary view"},

	// A view's engine performs its worker's own file operations: each is the worker's syscall, which a
	// replacement cannot express.
	{Key: "internal/layeredfs/backing_unix.go", Reason: "opens a view's backing file for the worker's own reads and writes"},
	{Key: "internal/layeredfs/handles_node.go", Reason: "creates the file a worker's open asked for"},
	{Key: "internal/layeredfs/rename_readdir.go", Reason: "performs the rename a worker asked for inside its private Git directory"},
	{Key: "internal/layeredfs/git_sync.go", Reason: "writes a worker's edit through to its private Git directory"},

	// A test names the pause marker in its own temporary directory and removes it to resume.
	{Key: "internal/layeredfs/adapter/flushhelper/flushhelper.go", Reason: "a test's pause marker holding the helper's PID"},

	// Worker branches are unpublished until snapshot completion names them complete.
	{Key: "internal/layeredfs/adapter/eagercopy_content.go", Reason: "O_EXCL file in an unpublished worker tree; SnapshotComplete publishes the assembled tree"},
	{Key: "internal/layeredfs/adapter/eagercopy_lower.go", Reason: "applies a parent layer to an unpublished worker tree; SnapshotComplete publishes the assembled tree"},
	{Key: "internal/layeredfs/recovery/reconstruct.go", Reason: "reconstructs an unpublished branch under its provision lock; SnapshotComplete publishes it"},
	{Key: "internal/layeredfs/recovery/stacked.go", Reason: "reconstructs an unpublished branch under its provision lock; SnapshotComplete publishes it"},

	// Copies into a staging tree the caller promotes or discards whole.
	{Key: "internal/backup/stage.go", Reason: "streams into an exclusive staging tree the caller promotes"},
	{Key: "internal/howl/workspace/saved_copy.go", Reason: "copies damaged chat databases into the staging tree the caller promotes"},
	{Key: "internal/extpacks/install.go", Reason: "copies a source tree into staging before package_transaction promotes it"},

	// Desktop trash relocations and spec metadata outside workspace transactions.
	{Key: "internal/desktoptrash/trash_linux.go", Reason: "implements FreeDesktop Trash specification by writing .trashinfo and relocating to files directory"},

	// These paths have no prior content to preserve.
	{Key: "internal/browserengine/provision.go", Reason: "copies a downloaded browser tree into a fresh provisioning directory, then publishes a completion marker"},
	{Key: "internal/decide/bialy/provision.go", Reason: "renames each digest-verified checkpoint file into its model directory, then publishes a completion marker"},
	{Key: "internal/hostlock/hostlock.go", Reason: "advisory pid stamp written under the lock it names; best-effort by design"},
	{Key: "cmd/lycaon-perf/fixtures.go", Reason: "generated disposable benchmark tree under a fresh scratch root; no durable or prior content exists"},
	{Key: "internal/testdbfixture/open.go", Reason: "clones cached database template into disposable test fixture path"},

	// Maintenance commands write generated checkout artifacts.
	{Key: "internal/approvalregistry/registry.go", Reason: "generated registry artifact written by ./task codegen:approval-explanations"},
	{Key: "internal/oar/integrity.go", Reason: "generated guidance registry written by ./task codegen:guidance-registry"},
	{Key: "internal/website/output.go", Reason: "generated site data written into the website checkout by its sync script"},

	// CLI output failures are returned to the operator.
	{Key: "cmd/lycaon-debug/eval_tool_usage.go", Reason: "operator-selected report path"},
	{Key: "cmd/lycaon/completion.go", Reason: "shell completion script written to an operator-selected path"},
	{Key: "cmd/lycaon/extensions_theme.go", Reason: "theme export written to an operator-selected path"},
	{Key: "cmd/decide-rerank/eval.go", Reason: "evaluation report written to an operator-selected path"},
	{Key: "cmd/decide-rerank/units.go", Reason: "training units written to an operator-selected path"},
}

// runVarsHome is the vars primitive's own file.
const runVarsHome = "internal/workflow/runstate/variables.go"

// runVarsCallerHoldsLock participates in a wider caller-managed critical section.
const runVarsCallerHoldsLock = "stampLocked"

var runVars = []invariants.Invariant{{
	Name:    "run-vars-written-by-the-primitive",
	Claim:   "Scaffold vars are written only by the primitive, which loads the run under its lock immediately before the compare-and-set.",
	Anchors: []invariants.Anchor{invariants.GoPath(runVarsHome), invariants.Func("internal/workflow/runstate", "Variables."+runVarsCallerHoldsLock)},
	Exempt: []invariants.Exemption{
		{Key: runVarsHome + ":Variables.stampLocked", Reason: "the vars primitive commits the freshly loaded revision"},
		{Key: runVarsHome + ":Variables.stampLocked:caller-lock", Reason: "the caller holds the lock through the whole stamp"},
		{Key: "internal/workflow/approval_service.go:Approvals.recordHumanApproval", Reason: "the approval transaction commits vars and the approval record together"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			for _, w := range runVarsWritingFuncs(f.Syntax()) {
				site := f.Rel + ":" + invariants.FuncName(w.decl)
				r.ReportAt(w.writePos, site, "writes vars outside %s", runVarsHome)
				w.checkFreshLoad(r, site)
			}
		}
	},
}, {
	Name:    "run-vars-primitive-takes-no-run",
	Claim:   "A writer that accepts a run could commit against a stale revision; it takes a RunVarsMutation instead.",
	Anchors: []invariants.Anchor{invariants.GoPath(runVarsHome)},
	Check: func(r *invariants.Run) {
		f := r.GoFile(runVarsHome)
		f.Funcs(func(fn *ast.FuncDecl) {
			for _, param := range fn.Type.Params.List {
				if star, ok := param.Type.(*ast.StarExpr); ok && invariants.TypeName(star.X) == "WorkflowRun" {
					r.ReportAt(param.Pos(), f.Site(param.Pos()), "%s accepts a caller-supplied run", fn.Name.Name)
				}
			}
		})
	},
}}

type runVarsWriter struct {
	decl     *ast.FuncDecl
	writePos token.Pos
	loadPos  token.Pos
	lockPos  token.Pos
	hasLoad  bool
	hasLock  bool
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
		w := runVarsWriter{decl: fn}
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
			}
			return true
		})
		if w.writePos.IsValid() {
			out = append(out, w)
		}
	}
	return out
}

// An approved writer still needs a fresh revision read under the lock.
func (w runVarsWriter) checkFreshLoad(r *invariants.Run, site string) {
	if !w.hasLock {
		r.ReportAt(w.writePos, site+":caller-lock", "commits vars without locking the run")
	}
	switch {
	case !w.hasLoad:
		r.ReportAt(w.writePos, site+":load", "commits vars without loading the run in the same function")
	case w.loadPos > w.writePos:
		r.ReportAt(w.loadPos, site+":load", "loads the run after committing vars")
	case w.hasLock && w.lockPos > w.loadPos:
		r.ReportAt(w.loadPos, site+":load", "loads the run before taking the lock, so the compare-and-set could carry a pre-lock revision")
	}
}
