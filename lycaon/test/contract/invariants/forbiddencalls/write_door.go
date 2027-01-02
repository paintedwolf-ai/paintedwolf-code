package forbiddencalls

import (
	"go/ast"
	"go/token"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var writeDoor = []invariants.Invariant{{
	Name:    "durable-writes-go-through-one-door",
	Claim:   "Durable writes go through internal/fseffect, which stages a whole replacement, commits it atomically, and leaves a newer file that another program saved meanwhile. No new code may rename over a file: the exemptions name every place that does and what its rename can replace.",
	Anchors: []invariants.Anchor{invariants.Package("internal/fseffect")},
	Exempt:  doorExemptions,
	Check: func(r *invariants.Run) {
		writeTargets := []invariants.Identity{
			{Pkg: "os", Name: "Rename"},
			{Pkg: "os", Name: "WriteFile"},
			{Pkg: "os", Name: "Create"},
			{Pkg: "os", Name: "OpenFile"},
		}
		renames := append(slices.Clone(writeTargets), []invariants.Identity{
			{Pkg: "syscall", Name: "Rename"},
			{Pkg: "syscall", Name: "Renameat"},
			{Pkg: "golang.org/x/sys/unix", Name: "Rename"},
			{Pkg: "golang.org/x/sys/unix", Name: "RenamexNp"},
			{Pkg: "golang.org/x/sys/unix", Name: "Renameat"},
			{Pkg: "golang.org/x/sys/unix", Name: "Renameat2"},
			{Pkg: "golang.org/x/sys/unix", Name: "RenameatxNp"},
			// The door's own rename replaces without a comparison.
			{Pkg: internalPath + "fseffect", Name: "Rename"},
		}...)
		// Files of another platform have no types, so a method is looked for only
		// where the file can name its receiver.
		rootRenames := append(slices.Clone(renames), invariants.Identity{Pkg: "os", Recv: "Root", Name: "Rename"})
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config") {
			type writeHit struct {
				pos token.Pos
				key string
			}
			var found []writeHit
			targets := renames
			switch {
			case path.Dir(f.Rel) == "internal/fseffect":
				targets = writeTargets
			case f.Imports("os"):
				targets = rootRenames
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Object.Name == "OpenFile" {
					if ref.Use == invariants.RefCall && !openFileWrites(r, f, ref.Node.(*ast.CallExpr)) {
						return
					}
				}
				key := f.Rel
				// A rename is exempt only in its own function: beside an exempt
				// write, another one could replace a person's file.
				if strings.HasPrefix(ref.Object.Name, "Rename") {
					if fn := f.EnclosingFunc(ref.Pos); fn != nil {
						key += ":" + invariants.FuncName(fn)
					}
					found = append(found, writeHit{pos: ref.Pos, key: key + ":rename"})
					return
				}
				switch f.Rel {
				case "internal/eval/toolusage/suite_run.go":
					if fn := f.EnclosingFunc(ref.Pos); fn != nil {
						key = f.Rel + ":" + invariants.FuncName(fn)
					}
					if ref.Object.Name == "OpenFile" && ref.Use == invariants.RefCall && openFileExclusive(r, f, ref.Node.(*ast.CallExpr)) {
						key += ":exclusive"
					}
				case "cmd/codegen-detection-packs/structured_cloud.go":
					if fn := f.EnclosingFunc(ref.Pos); fn != nil {
						key = f.Rel + ":" + invariants.FuncName(fn)
					}
				}
				found = append(found, writeHit{pos: ref.Pos, key: key})
			}, targets...)
			for _, hit := range found {
				r.ReportAt(hit.pos, invariants.ID{Call: "check", Finding: "violation", Key: hit.key}, "durable write outside internal/fseffect; route it through the door or record the property the door cannot express")
			}
		}
	},
}}

// openFileExclusive reports OpenFile flags that enforce exclusive creation (O_CREATE|O_EXCL).
func openFileExclusive(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr) bool {
	if len(call.Args) < 2 {
		return false
	}
	var hasCreate, hasExcl bool
	r.RefsTo(f, call.Args[1], func(ref invariants.Reference) {
		switch ref.Object.Name {
		case "O_CREATE":
			hasCreate = true
		case "O_EXCL":
			hasExcl = true
		}
	}, invariants.Identity{Pkg: "os", Name: "O_CREATE"}, invariants.Identity{Pkg: "os", Name: "O_EXCL"})
	return hasCreate && hasExcl
}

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
	{Call: "check", Finding: "violation", Key: "cmd/codegen-client-notices/main.go", Reason: "generates TypeScript client notices in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-contribution-facts/main.go", Reason: "generates contribution facts in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-contribution-inventory/main.go", Reason: "generates contribution inventory in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-credential-names/main.go", Reason: "generates credential variable names in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-den-fonts/main.go", Reason: "generates bundled Den font declarations in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-dependency-inventory/main.go", Reason: "generates dependency inventory in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-dependency-inventory/nix_bun.go:generateNixBun:rename", Reason: "generates staged Bun input for Nix in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-detection-packs/emit.go", Reason: "generates detection pack declarations in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-guidance-registry/review_facts.go", Reason: "generates typed review facts in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-host-markers/main.go", Reason: "generates TypeScript host markers in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-native-tool-contracts/main.go", Reason: "generates native tool contracts in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-operations/main.go", Reason: "generates operation declarations in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-policy-codes/main.go", Reason: "generates policy code constants in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-reader-facts/reader_facts_gen.go", Reason: "generates typed reader facts in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-reader-facts/reader_free_gen.go", Reason: "generates the catalog of templates without reader facts in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-record-relations/main.go", Reason: "generates the compiled record relations as a Go source file in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-theme-tokens/main.go", Reason: "generates theme token definitions in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-tool-command-equivalence/paths.go", Reason: "generates command equivalence mappings in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-released-inventory/main.go", Reason: "generates the released tool list in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-tool-presentation/main.go", Reason: "generates tool presentation definitions in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-toolchain-catalog/main.go", Reason: "generates the toolchain catalog in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-vocabulary-catalog/main.go", Reason: "generates vocabulary catalog in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-web-research-catalog/main.go", Reason: "generates web research catalog in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-wire-enums/main.go", Reason: "generates staged wire enum declarations in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-worker-branch-tools/main.go", Reason: "generates worker branch tool definitions in the checkout"},
	{Call: "check", Finding: "violation", Key: "cmd/codegen-workspace-schema/main.go", Reason: "generates the workspace SQLite schema reference in the checkout"},

	{Call: "check", Finding: "violation", Key: "internal/fseffect/file_lock_unix.go", Reason: "opens a lock file to hold an advisory lock and writes no content"},

	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/editor_secrets_fixtures.go", Reason: "disposable test tree: editor source with secret markers"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/extensions_fixtures.go", Reason: "disposable test tree: extension manifest"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/findings_fixtures.go", Reason: "disposable test tree: Go source for findings"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/git_repository_fixtures.go", Reason: "disposable test tree: repository seed files"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/project_trust_fixtures.go", Reason: "disposable test tree: project trust inputs"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/providers_fixtures.go", Reason: "disposable test tree: provider settings"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/search_symbols_fixtures.go", Reason: "disposable test tree: symbol search inputs"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/source_commit_history_fixtures.go", Reason: "disposable test tree: source revisions for history queries"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/source_comparisons_fixtures.go", Reason: "disposable test tree: repository contents for diff comparisons"},
	{Call: "check", Finding: "violation", Key: "internal/api/contractfixture/source_content_fixtures.go", Reason: "disposable test tree: source bytes for content reads"},
	{Call: "check", Finding: "violation", Key: "internal/testbaseline/baseline.go", Reason: "disposable test tree: baseline fixture files"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/extpackstest/fixtures.go", Reason: "disposable test tree: extension pack contents"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/gittest/credentials.go", Reason: "disposable test tree: Git credential helper"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/gittest/replaced_file_unix.go", Reason: "disposable test tree: file replacement fixture"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/gittest/replaced_file_unix.go:RequireOrdinaryFile:rename", Reason: "disposable test tree: file replacement fixture"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/gittest/replaced_file_unix.go:offerThroughPipe:rename", Reason: "disposable test tree: file replacement fixture"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/gittest/workdir.go", Reason: "disposable test tree: linked-storage workdir fixture"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/localdatatest/markers.go", Reason: "disposable test tree: protected local data markers"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/mappedfile/mappedfile.go", Reason: "disposable test tree: writable memory mapping backing file"},
	{Call: "check", Finding: "violation", Key: "internal/testutil/scantest/osv_export.go", Reason: "disposable test tree: OSV archive for the scanner"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/repochangetest/deliveries_testsupport.go", Reason: "disposable test tree: filesystem change fixture for watch delivery tests"},
	{Call: "check", Finding: "violation", Key: "internal/repochange/repochangetest/deliveries_testsupport.go:Fixture.Rename:rename", Reason: "disposable test tree: the rename a watch delivery test asks for"},
	{Call: "check", Finding: "violation", Key: "internal/testvolume/clone.go", Reason: "disposable test tree: exclusive destination of a volume clone"},

	{Call: "check", Finding: "violation", Key: "internal/fileclone/probe.go", Reason: "O_EXCL volume-capability probe in a private temporary directory; its fsynced input and clone are removed before return, never published as durable content"},
	{Call: "check", Finding: "violation", Key: "internal/browser/download.go:moveDownloadToHold:rename", Reason: "moves a completed download into a folder made for this hold, under a number used once, so it replaces nothing"},
	{Call: "check", Finding: "violation", Key: "internal/git/index_lock.go", Reason: "Git .git/index.lock exclusive creation (Link/O_EXCL) and ModTime-preserving staged swap under the index lock"},
	{Call: "check", Finding: "violation", Key: "internal/git/index_lock.go:indexLock.replaceWith:rename", Reason: "promotes the staged index while the host holds Git's index lock"},
	{Call: "check", Finding: "violation", Key: "internal/scan/installed/verify.go", Reason: "ephemeral installed-scanner fixtures in an owned temporary directory removed before return"},
	// Content-addressed stores determine the destination after streaming.
	{Call: "check", Finding: "violation", Key: "internal/sourceblob/store.go", Reason: "stream-then-name: the object's destination is its digest"},
	{Call: "check", Finding: "violation", Key: "internal/sourceblob/store.go:Store.promote:rename", Reason: "names an object by its digest, so what it replaces has the same content or is damaged"},

	// The door's replacing rename and its equals below the os package.
	{Call: "check", Finding: "violation", Key: "internal/modelstore/revisions.go:Store.materializeRevision:rename", Reason: "promotes a complete model revision whole in the host's model store, where nobody edits"},
	{Call: "check", Finding: "violation", Key: "internal/modelstore/partial.go:Store.publishPartial:rename", Reason: "names a verified download by its digest, so what it replaces has the same content or is damaged"},
	{Call: "check", Finding: "violation", Key: "internal/modelstore/artifacts.go:Store.stage:rename", Reason: "names a verified artifact by its digest, so what it replaces has the same content or is damaged"},
	{Call: "check", Finding: "violation", Key: "internal/projectremoval/managed_files.go:ManagedFiles.removeTree:rename", Reason: "moves a managed folder that carries its removal marker aside to remove it"},
	{Call: "check", Finding: "violation", Key: "internal/confine/linuxsandbox/perform_calls_linux.go:creationFloors.rename:rename", Reason: "a confined program's own rename in a project: it replaces what lies there because the program asked, as outside the sandbox, and the kernel gives that program the answer"},
	{Call: "check", Finding: "violation", Key: "internal/pythonruntime/native_wasi_host_fs.go:hostDirSysFS.Rename:rename", Reason: "a Python program's own rename in a project: it replaces what lies there because the program asked, as any Python does"},
	{Call: "check", Finding: "violation", Key: "internal/pythonruntime/temp_fs.go:ConfinedTempFS.Rename:rename", Reason: "a Python program's own rename among its temporary files, which hold nothing of a person's"},
	{Call: "check", Finding: "violation", Key: "internal/pythonruntime/image_stage.go:replaceDirectoryAtomic:rename", Reason: "promotes a runtime image whole in the host's own store, with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/pythonruntime/image_stage.go:ReplaceBundlePairAtomic:rename", Reason: "promotes a runtime image whole in the host's own store, with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/pythonruntime/image_stage.go:backupIfPresent:rename", Reason: "promotes a runtime image whole in the host's own store, with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/blobstore/blobstore.go:Store.commitReplacement:rename", Reason: "names a verified blob by its digest, so what it replaces has the same content or is damaged"},
	{Call: "check", Finding: "violation", Key: "internal/scan/drivers/bundled/opengrep_runtime.go:buildAndPublishRuntime:rename", Reason: "promotes a prepared runtime whole in the host's own cache, where nobody edits"},
	{Call: "check", Finding: "violation", Key: "internal/scan/drivers/bundled/opengrep_runtime.go:moveOrCopyDir:rename", Reason: "promotes a prepared runtime whole in the host's own cache, where nobody edits"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/checkpoint/store.go:stagedBlobs.commit:rename", Reason: "names blobs by digest and manifests by checkpoint ID inside the checkpoint store; project files are landed elsewhere, through the door"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/checkpoint/store.go:Store.commitManifestAndLatest:rename", Reason: "names blobs by digest and manifests by checkpoint ID inside the checkpoint store; project files are landed elsewhere, through the door"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/checkpoint/store.go:Store.RemoveCheckpoint:rename", Reason: "names blobs by digest and manifests by checkpoint ID inside the checkpoint store; project files are landed elsewhere, through the door"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/private_repo.go:openedRepo.borrowFrom:rename", Reason: "rewrites the object lookup of a worker's private repository, which only the host writes"},
	{Call: "check", Finding: "violation", Key: "internal/backup/apply_publication.go:installFileAtomic:rename", Reason: "installs the backup a person chose into the host's own folder at startup, over files the recovery snapshot already holds"},
	{Call: "check", Finding: "violation", Key: "internal/backup/apply_publication.go:installSymlinkAtomic:rename", Reason: "installs the backup a person chose into the host's own folder at startup, over files the recovery snapshot already holds"},
	{Call: "check", Finding: "violation", Key: "internal/backup/upgrade_recovery.go:publishRecoveryDirectory:rename", Reason: "gives a recovery snapshot a new random name, which replaces nothing"},

	// Directory transactions promote and roll back whole trees.
	{Call: "check", Finding: "violation", Key: "cmd/codegen-detection-packs/structured_cloud.go:generateStructuredCloudPacksWithCatalog:rename", Reason: "whole-directory exchange with backup and rollback of the replaced generated pack tree"},
	{Call: "check", Finding: "violation", Key: "internal/editoroutbox/capture.go", Reason: "streams published frames into the backup caller's private staging tree before whole-tree publication"},
	{Call: "check", Finding: "violation", Key: "internal/detectionpack/import.go", Reason: "copies pack files into the staged tree that the import promotes"},
	{Call: "check", Finding: "violation", Key: "internal/detectionpack/import.go:commitImport:rename", Reason: "directory promotion with rollback of the replaced pack tree"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/meta_install.go:RemoveMetaPack:rename", Reason: "directory promotion with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/meta_transaction.go:metaRootTransaction.publish:rename", Reason: "recoverable directory promotion with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/meta_transaction.go:restoreMetaRoot:rename", Reason: "recoverable directory promotion with backup and rollback"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/package_transaction.go:storeReleaseCandidate:rename", Reason: "directory promotion of a staged package tree"},
	{Call: "check", Finding: "violation", Key: "internal/packagegeneration/materialize.go:layout.materialize:rename", Reason: "directory promotion of a verified package generation tree"},
	{Call: "check", Finding: "violation", Key: "internal/project/promotion_engine.go:diskPromotionFiles.Rename:rename", Reason: "moves whole folders between the chosen name and two names of its own; the system refuses to put a folder over a file or over a folder that holds something, so nothing saved there meanwhile is lost"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_git.go", Reason: "builds a private Git directory in staging and promotes it whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_git.go:defaultSeedGitInitializer:rename", Reason: "promotes a complete private Git directory whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/salvage.go", Reason: "directory promotion of a completely salvaged quarantine tree"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/salvage.go:preserveInQuarantineLocked:rename", Reason: "directory promotion of a completely salvaged quarantine tree"},

	// An external writer creates this staging file.
	{Call: "check", Finding: "violation", Key: "internal/db/store_schema.go:publishSnapshot:rename", Reason: "SQLite VACUUM INTO writes the staged snapshot; the door uses its staging file"},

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
	{Call: "check", Finding: "violation", Key: "internal/eval/toolusage/suite_run.go:claimSuiteReportPath:exclusive", Reason: "O_EXCL report path claim refuses collisions without replacing an existing report"},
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
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_repo.go:initializePrivateRepo:rename", Reason: "promotes a fully captured private Git directory whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/materialized_seed.go:Manager.AdoptMaterializedView:rename", Reason: "installs a seed's fully built private Git directory whole, before the view is published"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go", Reason: "opens a private Git metadata file for the view's own serving handle"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store.go", Reason: "first-open marker of a new object store; no prior content exists"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_gc.go", Reason: "stream-then-name: a retained object's destination is its digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_gc.go:collectUnleasedPacksLocked:rename", Reason: "sets unused packs of the host's own object store aside before it removes them, and brings back a set it could not take whole"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_gc.go:copyFileAtomicReadOnlyFromRoot:rename", Reason: "names a retained object by its digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/check_repo.go", Reason: "fills a check repository removed after use, then moves the verified packs Git named by their digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/check_repo.go:checkRepo.movePacks:rename", Reason: "moves verified packs that Git named by their digest"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/worker_objects.go", Reason: "O_EXCL copies in a private check repository removed on cleanup; nothing durable is written here"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/checkpoint/git_publish.go:admitPack:rename", Reason: "names a verified pack by its digest"},
	{Call: "check", Finding: "violation", Key: "internal/gitrepo/metadata.go", Reason: "fills a scratch bare repository its caller removes after use"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/nfsdarwin/nfsdarwin.go", Reason: "capability probe confined to a private temporary view"},

	// A view's engine performs its worker's own file operations: each is the worker's syscall, which a
	// replacement cannot express.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/backing_unix.go", Reason: "opens a view's backing file for the worker's own reads and writes"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/backing_unix.go:renameBackingFile:rename", Reason: "performs the rename a worker asked for in its own view"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/handles_node.go", Reason: "creates the file a worker's open asked for"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/rename_readdir.go:commitFileRename:rename", Reason: "performs the rename a worker asked for inside its private Git directory"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/rename_readdir.go:renameDirectorySubtree:rename", Reason: "performs the rename a worker asked for inside its private Git directory"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/git_sync.go", Reason: "writes a worker's edit through to its private Git directory"},

	// A test names the pause marker in its own temporary directory and removes it to resume.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/flushhelper/flushhelper.go", Reason: "a test's pause marker holding the helper's PID"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/flushhelper/flushhelper.go:serve:rename", Reason: "a test's pause marker holding the helper's PID"},

	// Worker branches are unpublished until snapshot completion names them complete.
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_content.go", Reason: "O_EXCL file in an unpublished worker tree; SnapshotComplete publishes the assembled tree"},
	{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/tree_writer.go", Reason: "writes checkpoint entries into an unpublished worker tree; SnapshotComplete publishes the assembled tree"},

	// Copies into a staging tree the caller promotes or discards whole.
	{Call: "check", Finding: "violation", Key: "internal/backup/stage.go", Reason: "streams into an exclusive staging tree the caller promotes"},
	{Call: "check", Finding: "violation", Key: "internal/howl/workspace/saved_copy.go", Reason: "copies damaged chat databases into the staging tree the caller promotes"},
	{Call: "check", Finding: "violation", Key: "internal/extpacks/install.go", Reason: "copies a source tree into staging before package_transaction promotes it"},

	// Desktop trash relocations and spec metadata outside workspace transactions.
	{Call: "check", Finding: "violation", Key: "internal/desktoptrash/trash_linux.go", Reason: "implements FreeDesktop Trash specification by writing .trashinfo and relocating to files directory"},

	// These paths have no prior content to preserve.
	{Call: "check", Finding: "violation", Key: "internal/browserengine/provision.go", Reason: "copies a downloaded browser tree into a fresh provisioning directory, then publishes a completion marker"},
	{Call: "check", Finding: "violation", Key: "internal/browserengine/provision.go:publishBrowserStage:rename", Reason: "gives a complete browser tree its versioned name in the host's own store"},
	{Call: "check", Finding: "violation", Key: "internal/decide/bialy/provision.go", Reason: "publishes a completion marker into a model directory that the host fills"},
	{Call: "check", Finding: "violation", Key: "internal/decide/bialy/provision.go:fetchFile:rename", Reason: "names a digest-verified checkpoint file in the host's own model folder"},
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

// runVarsLoader loads the run and hands it to the write it was given, once for
// each attempt.
const runVarsLoader = "writeVarsLocked"

// runVarsCallerHoldsLock participates in a wider caller-managed critical section.
const runVarsCallerHoldsLock = "stampLocked"

// runVarsLockedStamps are the primitive's stamps whose caller holds the lock.
// The exported one only forwards, so its own callers answer for the lock.
var runVarsLockedStamps = []string{runVarsCallerHoldsLock, "StampLocked"}

var runVars = []invariants.Invariant{{
	Name:    "run-vars-written-by-the-primitive",
	Claim:   "Scaffold vars are written only by the primitive, which loads the run under its lock immediately before the compare-and-set.",
	Anchors: []invariants.Anchor{invariants.GoPath(runVarsHome), invariants.Func("internal/workflow/runstate", "Variables."+runVarsCallerHoldsLock)},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: runVarsHome + ":Variables.stampLocked", Reason: "the vars primitive commits the freshly loaded revision"},
		{Call: "check", Finding: "violation", Key: runVarsHome + ":Variables.stampLocked:caller-lock", Reason: "the caller holds the lock through the whole stamp"},
		{Call: "check", Finding: "violation", Key: "internal/workflow/approval_service.go:Approvals.recordHumanApproval", Reason: "the approval transaction commits vars and the approval record together"},
	},
	Check: func(r *invariants.Run) {
		held := runVarsLockHolders(r)
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			for _, w := range runVarsWritingFuncs(f.Syntax(), f.Rel == runVarsHome && loadsBeforeItsWrite(f.Syntax())) {
				site := f.Rel + ":" + invariants.FuncName(w.decl)
				r.ReportAt(w.writePos, invariants.ID{Call: "check", Finding: "violation", Key: site}, "writes vars outside %s", runVarsHome)
				w.checkFreshLoad(r, site)
			}
			for _, decl := range f.Syntax().Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil || f.Rel == runVarsHome && invariants.FuncName(fn) == "Variables.StampLocked" {
					continue
				}
				var lockPos, stampPos token.Pos
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					switch {
					case sel.Sel.Name == "Lock" || held.named(sel.Sel.Name) && held[r.ResolveCall(f, call).Object]:
						if !lockPos.IsValid() {
							lockPos = call.Pos()
						}
					case !stampPos.IsValid() && slices.Contains(runVarsLockedStamps, sel.Sel.Name):
						callee := r.ResolveCall(f, call)
						if callee.IsResolved() && callee.Object.Pkg == internalPath+"workflow/runstate" && callee.Object.Recv == "Variables" {
							stampPos = call.Pos()
						}
					}
					return true
				})
				if stampPos.IsValid() && (!lockPos.IsValid() || lockPos > stampPos) {
					site := f.Rel + ":" + invariants.FuncName(fn)
					r.ReportAt(stampPos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":stamp-lock"}, "calls %s without acquiring the lock first", runVarsCallerHoldsLock)
				}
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
					r.ReportAt(param.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(param.Pos())}, "%s accepts a caller-supplied run", fn.Name.Name)
				}
			}
		})
	},
}}

// runVarsHolders are the functions that return with the lock held, together with
// what releases it.
type runVarsHolders map[invariants.Identity]bool

func (h runVarsHolders) named(name string) bool {
	for id := range h {
		if id.Name == name {
			return true
		}
	}
	return false
}

func runVarsLockHolders(r *invariants.Run) runVarsHolders {
	held := runVarsHolders{}
	for _, f := range r.GoFiles(invariants.Production, "internal/workflow") {
		f.Funcs(func(fn *ast.FuncDecl) {
			if fn.Body != nil && returnsRelease(fn) && locksRunVars(r, f, fn) {
				held[invariants.Identity{Pkg: f.Pkg, Recv: invariants.ReceiverType(fn), Name: fn.Name.Name}] = true
			}
		})
	}
	return held
}

// returnsRelease reports a result of type func(), and nothing deferred that
// could release the lock on return.
func returnsRelease(fn *ast.FuncDecl) bool {
	if fn.Type.Results == nil {
		return false
	}
	released := slices.ContainsFunc(fn.Type.Results.List, func(result *ast.Field) bool {
		release, ok := result.Type.(*ast.FuncType)
		return ok && len(release.Params.List) == 0 && release.Results == nil
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, deferred := n.(*ast.DeferStmt); deferred {
			released = false
		}
		return true
	})
	return released
}

func locksRunVars(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) bool {
	locks := false
	lock := invariants.Identity{Pkg: internalPath + "workflow/runstate", Recv: "Variables", Name: "Lock"}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, later := n.(*ast.FuncLit); later {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == lock.Name && r.ResolveCall(f, call).Object == lock {
				locks = true
			}
		}
		return true
	})
	return locks
}

type runVarsWriter struct {
	decl     *ast.FuncDecl
	writePos token.Pos
	loadPos  token.Pos
	lockPos  token.Pos
	hasLoad  bool
	hasLock  bool
}

// runVarsWritingFuncs returns each function that commits the vars row, with the
// positions of its lock, its run load, and its write. A write handed to a loader
// that loads first counts as loaded where the loader is called.
func runVarsWritingFuncs(file *ast.File, loaderLoads bool) []runVarsWriter {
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
			case runVarsLoader:
				if loaderLoads && !w.hasLoad {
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

// loadsBeforeItsWrite reports whether the loader reads the run before it calls
// the write that it was given.
func loadsBeforeItsWrite(file *ast.File) bool {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name != runVarsLoader {
			continue
		}
		writes := map[string]bool{}
		for _, param := range fn.Type.Params.List {
			if _, isFunc := param.Type.(*ast.FuncType); isFunc {
				for _, name := range param.Names {
					writes[name.Name] = true
				}
			}
		}
		var loadPos, writePos token.Pos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if fun.Sel.Name == "Get" && !loadPos.IsValid() {
					loadPos = call.Pos()
				}
			case *ast.Ident:
				if writes[fun.Name] && !writePos.IsValid() {
					writePos = call.Pos()
				}
			}
			return true
		})
		return loadPos.IsValid() && writePos.IsValid() && loadPos < writePos
	}
	return false
}

// An approved writer still needs a fresh revision read under the lock.
func (w runVarsWriter) checkFreshLoad(r *invariants.Run, site string) {
	if !w.hasLock {
		r.ReportAt(w.writePos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":caller-lock"}, "commits vars without locking the run")
	}
	switch {
	case !w.hasLoad:
		r.ReportAt(w.writePos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":load"}, "commits vars without loading the run in the same function")
	case w.loadPos > w.writePos:
		r.ReportAt(w.loadPos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":load"}, "loads the run after committing vars")
	case w.hasLock && w.lockPos > w.loadPos:
		r.ReportAt(w.loadPos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":load"}, "loads the run before taking the lock, so the compare-and-set could carry a pre-lock revision")
	}
}
