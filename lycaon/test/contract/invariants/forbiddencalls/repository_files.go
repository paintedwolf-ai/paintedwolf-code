package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/types"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// repositoryReaders read the files of a Git repository, which whoever can write the project controls.
var repositoryReaders = []string{
	"internal/git",
	"internal/gitexec",
	"internal/gitrepo",
	"internal/indexwatch",
	"internal/layeredfs/privategit",
	"internal/repochange",
	"internal/tools/native/gitcmd",
}

// workerRepositoryReaders handle repositories a worker can write.
var workerRepositoryReaders = []string{"internal/layeredfs/privategit", "internal/layeredfs/recovery", "internal/workspace"}

// projectRepositoryUsers reach the repositories of the person's project and of workers.
var projectRepositoryUsers = []string{
	"internal/layeredfs", "internal/layeredfs/adapter", "internal/layeredfs/checkpoint", "internal/layeredfs/claim",
	"internal/layeredfs/privategit", "internal/layeredfs/recovery",
	"internal/tools/native/gitcmd", "internal/workspace",
}

// plainOpens open a file whatever it is, and wait on a pipe.
var plainOpens = []string{
	"os.Open", "os.OpenFile", "os.ReadFile", "io/fs.ReadFile",
	"(*os.Root).Open", "(*os.Root).OpenFile", "(*os.Root).ReadFile",
}

var repositoryFiles = []invariants.Invariant{{
	// A pipe, a device or an endless file under a name Git uses must not hold the host up.
	Name:    "repository-files-are-read-by-one-reader",
	Claim:   "Readers use gitrepo to open files controlled by a repository.",
	Anchors: []invariants.Anchor{invariants.Func("internal/gitrepo", "OpenFileIn")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/git/local_store.go:localStore.ReadDir", Reason: "opens a repository directory with DirectoryOpenFlags"},
		{Call: "check", Finding: "violation", Key: "internal/gitexec/env.go:firstReadableFile", Reason: "probes system CA bundle files, not repository files"},
		{Call: "check", Finding: "violation", Key: "internal/gitexec/hostconfig.go:fileFingerprint", Reason: "hashes the user's host Git configuration, not a repository file"},
		{Call: "check", Finding: "violation", Key: "internal/gitrepo/repository_file.go:File.Open", Reason: "the safe repository-file reader itself"},
		{Call: "check", Finding: "violation", Key: "internal/gitrepo/repository_file.go:OpenFileIn", Reason: "the safe repository-file reader itself"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/repo_state.go:readDurableRepoRecord", Reason: "the host's own record of a view"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store.go:decodeAndValidatePersistedLeaseFile", Reason: "the retained store's own lease record"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_gc.go:syncStoreDirectory", Reason: "a folder of the retained store, opened to sync it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_stock.go:scanStoreDiskState", Reason: "objects of the retained store, which only the host writes"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/worker_objects.go:(*checkRepo).requireLooseNames", Reason: "an index the host's own Git wrote into the host's own folder"},
		{Call: "check", Finding: "violation", Key: "internal/repochange/repochangetest/settle.go:Settle", Reason: "test helper settling its own fixture folder"},
		{Call: "check", Finding: "violation", Key: "internal/repochange/watcher.go:openWatchDirectory", Reason: "opens only a directory to observe the watched volume and its change floor"},
		{Call: "check", Finding: "violation", Key: "internal/repochange/watcher_adopt.go:(*worktreeWatcher).adoptCreatedTreeMeasured", Reason: "opens a watched directory with DirectoryOpenFlags"},
	},
	Check: func(r *invariants.Run) {
		eachUse(r, repositoryReaders, func(f *invariants.GoFile, call *ast.CallExpr, ident *ast.Ident, name string, info *types.Info) {
			if slices.Contains(plainOpens, name) && !opensNoFileContent(info, name, call) {
				r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ident.Pos())}, "%s: read a repository's file through gitrepo.File, gitrepo.ReadFileIn or gitrepo.OpenFileIn", name)
			}
		})
	},
}, {
	// A worker can put a link or another folder in place of its repository between a check and its use.
	Name:    "worker-repositories-are-opened-by-one-reader",
	Claim:   "Worker repositories are opened through the private Git reader.",
	Anchors: []invariants.Anchor{invariants.Func("internal/layeredfs/privategit", "openPrivateRepo"), invariants.Func("internal/layeredfs/privategit", "openFolderIn")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/private_repo.go:openFolderBelow", Reason: "the reader: opens the trusted folder above the repository and walks down from it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/project_folder.go:openResolvedFolder", Reason: "the person's own project, opened via DirectoryRootPath and verified against replaced ancestors"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/discovery.go:resolveSourceRepoLayout", Reason: "the person's own project"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/discovery.go:statVerifiedObjectDir", Reason: "the person's own project"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/discovery.go:collectAuthorizedObjectDirs", Reason: "the person's own project"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_capture.go:openLayoutRoots", Reason: "the person's own project"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_import.go:openHostObjectRoot", Reason: "stores the host named itself"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_import.go:openAuthorizedObjectRoot", Reason: "the person's own project"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_capture.go:copyAndDigestCapturedMetadataToStage", Reason: "a repository the host is creating, before a worker has it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_capture.go:copyMetadataTree", Reason: "a repository the host is creating, before a worker has it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_capture.go:setupPrivateLinkedWorktreeMetadata", Reason: "a repository the host is creating, before a worker has it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/init_repo.go:initializePrivateRepo", Reason: "a repository the host is creating, before a worker has it"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go:(*gitAwareLowerProvider).Lstat", Reason: "a mounted view's repository, whose folder a worker reaches only through the mount"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go:(*gitAwareLowerProvider).ReadDir", Reason: "a mounted view's repository, whose folder a worker reaches only through the mount"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go:(*gitAwareLowerProvider).OpenRead", Reason: "a mounted view's repository, whose folder a worker reaches only through the mount"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/lower_provider.go:(*gitAwareLowerProvider).Readlink", Reason: "a mounted view's repository, whose folder a worker reaches only through the mount"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/root_io.go:readBoundedRegularFromDir", Reason: "the person's own project and seeds the host prepared"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_import.go:importStorePacksFromRoot", Reason: "the retained store, which only the host writes"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/worker_objects.go:checkedWorkerObjects", Reason: "the host's own copies in the host's own folder"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/store_stock.go:scanPackDir", Reason: "the retained store, which only the host writes"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/salvage.go:syncStagedTree", Reason: "a tree the host staged, opened to sync its folders"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_folder.go:visitBranchBases", Reason: "the state folder above all projects, to inventory workers"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_folder.go:openBranchProject", Reason: "the project folder above the workers on the state disk"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile.go:RefuseMountedBranch", Reason: "the parent of a branch, to check for mounted folders"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/privategit/disconnected.go:(*Manager).disconnectedRepositories", Reason: "a whole tree to locate disconnected repositories"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/exact_tree.go:PlanTreeExact", Reason: "a whole tree to plan the copy"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/exact_tree.go:FlushTree", Reason: "a whole tree to sync its contents"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/metadata_release.go:removeBranchMetadata", Reason: "the host metadata folder of a released branch"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/exact_tree.go:CopyTreeExact", Reason: "a whole tree, copied or hashed without reading a repository"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/exact_tree.go:TreeSHA256", Reason: "a whole tree, copied or hashed without reading a repository"},
	},
	Check: func(r *invariants.Run) {
		eachUse(r, workerRepositoryReaders, func(f *invariants.GoFile, _ *ast.CallExpr, ident *ast.Ident, name string, _ *types.Info) {
			if name == "os.OpenRoot" {
				r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ident.Pos())}, "open a worker's repository through openPrivateRepo or openViewRepo")
			}
		})
	},
}, {
	// In a linked worktree or a submodule .git is a file, so nothing lies below it by that name.
	Name:    "a-repository-is-found-by-the-resolver",
	Claim:   "Repository discovery resolves the Git directory even when .git is a file.",
	Anchors: []invariants.Anchor{invariants.Func("internal/layeredfs/privategit", "resolveSourceRepoLayout")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/reconstruct_git.go:restoreMadeRepository", Reason: "writes the .git folder of a repository the host makes anew, so there is none to find; a .git file in its place is replaced"},
	},
	Check: func(r *invariants.Run) {
		eachUse(r, projectRepositoryUsers, func(f *invariants.GoFile, call *ast.CallExpr, ident *ast.Ident, name string, info *types.Info) {
			if call != nil && (name == "path/filepath.Join" || name == "path.Join") && joinsBelowDotGit(info, call.Args) {
				r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ident.Pos())}, "a path below .git: ask resolveSourceRepoLayout or gitrepo.Discover where the repository lies")
			}
		})
	},
}}

func joinsBelowDotGit(info *types.Info, args []ast.Expr) bool {
	for i, arg := range args {
		value := info.Types[arg].Value
		if value == nil || value.Kind() != constant.String {
			continue
		}
		name := constant.StringVal(value)
		if strings.HasPrefix(name, ".git/") || strings.Contains(name, "/.git/") || (path.Base(name) == ".git" && i < len(args)-1) {
			return true
		}
	}
	return false
}

// eachUse visits every use of a function in dirs with the call it is made in, if any.
func eachUse(r *invariants.Run, dirs []string, visit func(*invariants.GoFile, *ast.CallExpr, *ast.Ident, string, *types.Info)) {
	uses := 0
	for _, pkg := range r.TypedPackages(dirs...) {
		syntax := pkg.Syntax()
		for i, f := range pkg.Files {
			calls := map[*ast.Ident]*ast.CallExpr{}
			ast.Inspect(syntax[i], func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					if selected, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok {
						calls[selected.Sel] = n
					}
				case *ast.Ident:
					if fn, ok := pkg.Info.Uses[n].(*types.Func); ok {
						uses++
						visit(f, calls[n], n, fn.FullName(), pkg.Info)
					}
				}
				return true
			})
		}
	}
	r.Expect(uses, "function uses in the repository readers")
}

// opensNoFileContent accepts an opened folder listing itself and a file opened only to write it.
func opensNoFileContent(info *types.Info, name string, call *ast.CallExpr) bool {
	if call == nil {
		return false
	}
	if name == "(*os.Root).Open" {
		folder := info.Types[call.Args[0]].Value
		return folder != nil && folder.Kind() == constant.String && constant.StringVal(folder) == "."
	}
	if name != "os.OpenFile" && name != "(*os.Root).OpenFile" {
		return false
	}
	flags := info.Types[call.Args[1]].Value
	if flags == nil {
		return false
	}
	set, exact := constant.Int64Val(flags)
	return exact && set&int64(os.O_WRONLY) != 0
}
