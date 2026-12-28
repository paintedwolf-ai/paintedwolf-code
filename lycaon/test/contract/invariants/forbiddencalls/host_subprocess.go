package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// forbiddenHostLaunchSubjects are host operations implemented natively.
var forbiddenHostLaunchSubjects = map[string]string{
	"move selected file to operating system trash": "use the native desktoptrash package instead of osascript, gio or powershell",
	"browser_quarantine_clear":                     "use native unix.Removexattr instead of the xattr CLI",
	"macOS idle-sleep assertion":                   "use the native IOKit IOPMAssertion instead of caffeinate",
	"account_shell_lookup":                         "use native getpwuid_r instead of dscacheutil",
	"loopback_listener_probe":                      "use the native lineage.Listeners socket tables instead of lsof",
}

// forbiddenCommandBinaries are CLIs whose host operations have native code.
var forbiddenCommandBinaries = map[string]string{
	"caffeinate":     "use the native hostpower IOKit power assertion",
	"osascript":      "use the native desktoptrash Foundation binding",
	"gio":            "use the native desktoptrash FreeDesktop implementation",
	"powershell":     "use the native desktoptrash Win32 SHFileOperationW",
	"powershell.exe": "use the native desktoptrash Win32 SHFileOperationW",
	"dscacheutil":    "use the native userpath getpwuid_r",
	"xattr":          "use native unix.Removexattr",
}

// subjectForwarders maps HostLaunch, and every function that passes one of
// its parameters straight through as HostLaunch's subject, to the argument
// position carrying the subject.
func subjectForwarders(r *invariants.Run, files []*invariants.GoFile) map[invariants.Identity]int {
	hostLaunch := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "HostLaunch"}
	out := map[invariants.Identity]int{hostLaunch: 0}
	for _, f := range files {
		f.Funcs(func(fn *ast.FuncDecl) {
			params := map[string]int{}
			i := 0
			for _, field := range fn.Type.Params.List {
				for _, name := range field.Names {
					params[name.Name] = i
					i++
				}
				if len(field.Names) == 0 {
					i++
				}
			}
			r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					return
				}
				call := ref.Node.(*ast.CallExpr)
				if len(call.Args) == 0 {
					return
				}
				if id, ok := call.Args[0].(*ast.Ident); ok {
					if at, isParam := params[id.Name]; isParam {
						out[invariants.Identity{Pkg: f.Pkg, Recv: invariants.ReceiverType(fn), Name: fn.Name.Name}] = at
					}
				}
			}, hostLaunch)
		})
	}
	return out
}

var hostSubprocess = []invariants.Invariant{{
	// Host subprocesses come from a closed, reasoned inventory, and none
	// shells out for an operation implemented natively.
	Name:    "host-subprocess-inventory",
	Claim:   "Host subprocesses come from a closed, reasoned inventory, and none shells out for an operation implemented natively.",
	Anchors: []invariants.Anchor{invariants.Func("internal/exec", "HostLaunch")},
	Exempt:  approvedHostLaunches,
	Check: func(r *invariants.Run) {
		files := r.GoFiles(invariants.Production, "internal", "cmd")
		subjectArg := subjectForwarders(r, files)
		forwarderTargets := make([]invariants.Identity, 0, len(subjectArg))
		for id := range subjectArg {
			forwarderTargets = append(forwarderTargets, id)
		}
		for _, f := range files {
			if invariants.Under(f, "internal/exec", "internal/confine") {
				continue
			}
			var forwarderBodies []*ast.BlockStmt
			f.Funcs(func(fn *ast.FuncDecl) {
				id := invariants.Identity{Pkg: f.Pkg, Recv: invariants.ReceiverType(fn), Name: fn.Name.Name}
				if _, ok := subjectArg[id]; ok {
					forwarderBodies = append(forwarderBodies, fn.Body)
				}
			})
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "host subprocess %s used as a value; its arguments cannot be checked", ref.Object.Name)
					return
				}
				call := ref.Node.(*ast.CallExpr)
				if at, ok := subjectArg[ref.Object]; ok && at < len(call.Args) {
					if subject, status := r.StringValue(f, call.Args[at], invariants.AcceptUse("non-constant subjects are reported below outside forwarder bodies")); status == invariants.StringConstant {
						if reason, forbidden := forbiddenHostLaunchSubjects[subject]; forbidden {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: subject}, "host subprocess %q: %s", subject, reason)
						} else if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: subject}) {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: subject}, "host subprocess %q is not in the inventory; use native Go or record why", subject)
						}
					} else if status == invariants.NotConstant && !posInBodies(forwarderBodies, call.Pos()) {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "host subprocess subject is not a constant; its arguments cannot be checked")
					}
				}
			}, forwarderTargets...)
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				for _, arg := range call.Args {
					if value, ok := invariants.LiteralString(arg); ok {
						if reason, forbidden := forbiddenCommandBinaries[path.Base(value)]; forbidden {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "invokes %q: %s", value, reason)
						}
					}
				}
			})
		}
	},
}}

func posInBodies(bodies []*ast.BlockStmt, pos token.Pos) bool {
	for _, body := range bodies {
		if body != nil && body.Pos() <= pos && pos <= body.End() {
			return true
		}
	}
	return false
}

// approvedHostLaunches is the closed inventory of host subprocess subjects.
var approvedHostLaunches = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "generation_engine", Reason: "resident local E4B generation runtime with host-admitted device work"},
	{Call: "check", Finding: "violation", Key: "bundle_verification", Reason: "inspects Apple code signatures and notarization tickets on packaged app bundles"},
	{Call: "check", Finding: "violation", Key: "git_version_probe", Reason: "verifies host git binary meets minimum engine version requirement"},
	{Call: "check", Finding: "violation", Key: "decide_engine", Reason: "resident local decision engine (bialy) that ranks candidates and answers turn decisions"},
	{Call: "check", Finding: "violation", Key: "ssh_agent_socket_lookup", Reason: "retrieves SSH_AUTH_SOCK from launchd environment on headless macOS launches"},
	{Call: "check", Finding: "violation", Key: "test volume", Reason: "attaches disk images for placement tests on macOS; test support, never in the product"},
	{Call: "check", Finding: "violation", Key: "test volume namespace", Reason: "re-runs a placement test in a private mount namespace on Linux; test support, never in the product"},
	{Call: "check", Finding: "violation", Key: "source outage volume", Reason: "mounts and detaches the loopback NFS volume of source-outage tests on macOS; test support, never in the product"},
	{Call: "check", Finding: "violation", Key: "mapped file fixture", Reason: "holds a test's shared mapping of a mount file in a child, so the test process serving the mount never faults on its pages; test support, never in the product"},
	{Call: "check", Finding: "violation", Key: "gnu reference version probe", Reason: "queries --version of host GNU utilities for differential tests; test support, never in the product"},
	{Call: "check", Finding: "violation", Key: "git", Reason: "executes Git CLI for worktree isolation, staging, signing, and repository management"},
	{Call: "check", Finding: "violation", Key: "git_config_query", Reason: "reads global and system git configuration cascade"},
	{Call: "check", Finding: "violation", Key: "git_identity_query", Reason: "queries author identity configured in host git"},
	{Call: "check", Finding: "violation", Key: "git_remote_query", Reason: "queries remote repository references"},
	{Call: "check", Finding: "violation", Key: "git_repo_config_audit", Reason: "audits repository-local git config for safety violations"},
	{Call: "check", Finding: "violation", Key: "log_config_editor", Reason: "spawns user interactive terminal editor ($EDITOR) for log configuration"},
	{Call: "check", Finding: "violation", Key: "logview_pipe", Reason: "executes user-authored shell pipeline in the TUI log viewer"},
	{Call: "check", Finding: "violation", Key: "document_extract_worker", Reason: "spawns memory-isolated child process for PDF/DOCX document extraction"},
	{Call: "check", Finding: "violation", Key: "release attestation verification", Reason: "runs GitHub CLI attestation verifier for signed releases"},
	{Call: "check", Finding: "violation", Key: "library scanner worker", Reason: "resident tree-sitter AST worker process for crash and leak containment"},
	{Call: "check", Finding: "violation", Key: "user_path_probe", Reason: "probes interactive login shell to recover user PATH on GUI launch"},
	{Call: "check", Finding: "violation", Key: "user_account_shell", Reason: "resolves the Linux account shell through configured NSS providers with bounded getent execution"},
	{Call: "check", Finding: "violation", Key: "toolchain_version_probe", Reason: "probes installed compilers and runtimes for version detection"},
	{Call: "check", Finding: "violation", Key: "fuse_mount", Reason: "mounts a worker view through fusermount3, the only unprivileged way to obtain a FUSE connection"},
	{Call: "check", Finding: "violation", Key: "fuse_unmount", Reason: "detaches a worker view through fusermount3, the only unprivileged way to remove a FUSE mount"},
	{Call: "check", Finding: "violation", Key: "fuse_probe", Reason: "proves a process outside the engine sees a probe mount coherently before selection trusts it"},
	{Call: "check", Finding: "violation", Key: "nfs_mount", Reason: "mounts a worker view through the system's mount_nfs, the only way to attach the built-in NFS client"},
	{Call: "check", Finding: "violation", Key: "nfs_unmount", Reason: "detaches a worker view through the system's umount and diskutil, the only way to remove a mount without privilege"},
	{Call: "check", Finding: "violation", Key: "fuse_barrier_flush", Reason: "re-executes the engine to flush a view's mount from a process that is not serving it, so the flush cannot deadlock on its server"},
	{Call: "check", Finding: "violation", Key: "nfs_barrier_flush", Reason: "re-executes the engine to flush a view's mount from a process that is not serving it, so the flush cannot deadlock on its server"},
	{Call: "check", Finding: "violation", Key: "nfs_probe", Reason: "proves a process outside the engine sees a probe mount coherently before selection trusts it"},
	{Call: "check", Finding: "violation", Key: "podman_machine_inspect", Reason: "reads a declared Podman machine's host API socket, which Podman computes from its runtime directory and records in no file"},
	{Call: "check", Finding: "violation", Key: "nix_generation_retention", Reason: "registers the running Nix store closure as an indirect GC root via the package-owned nix-store binary"},
}

// platformAdapters own platform differences under internal/ and report them
// as typed facts, unsupported included.
var platformAdapters = []string{"confine", "configlayout", "descriptors", "desktoptrash", "exec", "fseffect", "fspath", "gitcredential", "hostos", "hostprocess", "httpclient", "lineage", "nixgeneration", "osprocess", "pythonnative", "socketref"}

// platformConsumers consume adapter facts and never branch on the platform.
var platformConsumers = []string{"app/localmodels", "browser", "commandsurface", "commandprogram", "extpacks", "logview", "portablepython", "projectroot", "pythonruntime", "scan/drivers/library", "tools", "toolhost"}

// runtimePlatformBoundaries are the exact internal/ packages allowed to read
// runtime.GOOS or runtime.GOARCH directly. Every other package under internal/
// — including newly migrated and future packages — is denied by default.
var runtimePlatformBoundaries = map[string]string{
	"internal/api":                           "host identity wire report (OSName/Arch)",
	"internal/browserengine":                 "bundled browser artifact platform tuple",
	"internal/desktoptrash":                  "platform adapter receipt and diagnostics",
	"internal/gitengine":                     "pinned Git archive platform tuple",
	"internal/inference/driverenv":           "native driver architecture selection",
	"internal/layeredfs/adapter":             "layeredfs adapter targetOS default",
	"internal/layeredfs/adapter/adaptertest": "layeredfs test fixture targetOS guard",
	"internal/layeredfs/adapter/fuselinux":   "Linux FUSE adapter HostOS default",
	"internal/layeredfs/adapter/nfsdarwin":   "macOS NFS adapter HostOS default",
	"internal/ocrengine":                     "bundled OCR artifact platform tuple",
	"internal/packagegeneration":             "packaged generation artifact platform tuple",
	"internal/platform":                      "host identity board slice (OS/Arch)",
	"internal/prompts":                       "debug prompt platform_os variable",
	"internal/pythonnative":                  "native Python adapter host tuple and diagnostics",
	"internal/scan/bundled":                  "bundled scanner artifact platform tuple",
	"internal/scan/installed":                "installed scanner verification report and tuple",
	"internal/testsetup/confine":             "confinement refusal test witness selector",
}

var (
	platformOSNames = []string{
		"aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "js", "linux",
		"netbsd", "openbsd", "plan9", "solaris", "wasip1", "windows", "zos", "unix", "other",
	}
	platformArchNames = []string{
		"386", "amd64", "arm", "arm64", "loong64", "mips", "mips64", "mips64le", "mipsle",
		"ppc64", "ppc64le", "riscv64", "s390x", "wasm",
	}
)

var platform = []invariants.Invariant{{
	// The command environment's platform code lives in the declared adapters.
	Name:    "command-environment-platform-code-lives-in-adapters",
	Claim:   "The command environment's platform code lives in the declared adapters.",
	Anchors: platformDirAnchors(platformConsumers),
	Check: func(r *invariants.Run) {
		for _, finding := range platformFindings(r, platformConsumers) {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: platform difference outside the adapters %s", finding, strings.Join(platformAdapters, ", "))
		}
	},
}, {
	// Every declared adapter exists outside the consumers and carries
	// platform code, so declaring a consumer cannot satisfy the rule.
	Name:    "platform-adapter-declaration-is-current",
	Claim:   "Every declared adapter exists outside the consumers and carries platform code, so declaring a consumer cannot satisfy the rule.",
	Anchors: platformDirAnchors(platformAdapters),
	Check: func(r *invariants.Run) {
		for _, adapter := range platformAdapters {
			for _, consumer := range platformConsumers {
				if adapter == consumer || strings.HasPrefix(adapter, consumer+"/") {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: declared adapter lies inside consumer %s", adapter, consumer)
				}
			}
			if len(platformFindings(r, []string{adapter})) == 0 {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: declared adapter carries no platform code", adapter)
			}
		}
	},
}, {
	// Default-deny runtime.GOOS/GOARCH across all of internal/ outside explicit
	// declared boundaries, and reject stale boundary entries.
	Name:    "runtime-platform-checks-live-in-declared-boundaries",
	Claim:   "Default-deny runtime.GOOS/GOARCH across all of internal/ outside explicit declared boundaries, and reject stale boundary entries.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal")},
	Check: func(r *invariants.Run) {
		seen := make(map[string]bool, len(runtimePlatformBoundaries))
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			pkgDir := path.Dir(f.Rel)
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if _, allowed := runtimePlatformBoundaries[pkgDir]; !allowed {
					r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: runtime.%s check outside declared platform boundaries (%s)", r.Go().Position(ref.Pos), ref.Object.Name, pkgDir)
					return
				}
				seen[pkgDir] = true
			}, invariants.Identity{Pkg: "runtime", Name: "GOOS"}, invariants.Identity{Pkg: "runtime", Name: "GOARCH"})
		}
		for pkgDir := range runtimePlatformBoundaries {
			if !seen[pkgDir] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "%s: declared runtime platform boundary has no runtime.GOOS/GOARCH reference", pkgDir)
			}
		}
	},
}}

func platformDirAnchors(dirs []string) []invariants.Anchor {
	out := make([]invariants.Anchor, 0, len(dirs))
	for _, dir := range dirs {
		out = append(out, invariants.Dir("lycaon/internal/"+dir))
	}
	return out
}

// platformFindings lists platform-suffixed or platform-constrained files and
// runtime.GOOS or GOARCH checks below internal/<root>.
func platformFindings(r *invariants.Run, roots []string) []string {
	dirs := make([]string, 0, len(roots))
	for _, root := range roots {
		dirs = append(dirs, "internal/"+root)
	}
	var findings []string
	for _, f := range r.GoFiles(invariants.Production, dirs...) {
		if platformFileSuffix(path.Base(f.Rel)) {
			findings = append(findings, f.Rel+": platform-suffixed file")
		}
		syntax := f.Syntax()
		if platformBuildConstraint(syntax) {
			findings = append(findings, f.Rel+": platform build constraint")
		}
		r.RefsTo(f, syntax, func(ref invariants.Reference) {
			findings = append(findings, fmt.Sprintf("%s: runtime.%s check", r.Go().Position(ref.Pos), ref.Object.Name))
		},
			invariants.Identity{Pkg: "runtime", Name: "GOOS"},
			invariants.Identity{Pkg: "runtime", Name: "GOARCH"},
		)
		ast.Inspect(syntax, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					if osLit, ok := platformOSStringLiteral(node.X); ok {
						findings = append(findings, fmt.Sprintf("%s: hardcoded target OS comparison %q", r.Go().Position(node.Pos()), osLit))
					} else if osLit, ok := platformOSStringLiteral(node.Y); ok {
						findings = append(findings, fmt.Sprintf("%s: hardcoded target OS comparison %q", r.Go().Position(node.Pos()), osLit))
					}
				}
			case *ast.CaseClause:
				for _, expr := range node.List {
					if osLit, ok := platformOSStringLiteral(expr); ok {
						findings = append(findings, fmt.Sprintf("%s: hardcoded target OS case %q", r.Go().Position(expr.Pos()), osLit))
					}
				}
			}
			return true
		})
	}
	return findings
}

func platformOSStringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	val, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	// Exclude synthetic build-tag group names "unix" and "other" so only real
	// GOOS target names trigger hardcoded OS branching checks.
	if val == "unix" || val == "other" {
		return "", false
	}
	if slices.Contains(platformOSNames, val) {
		return val, true
	}
	return "", false
}

func platformFileSuffix(name string) bool {
	parts := strings.Split(strings.TrimSuffix(name, ".go"), "_")
	if len(parts) < 2 {
		return false
	}
	last := parts[len(parts)-1]
	return slices.Contains(platformOSNames, last) || slices.Contains(platformArchNames, last)
}

func platformBuildConstraint(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			break
		}
		for _, comment := range group.List {
			if !constraint.IsGoBuild(comment.Text) {
				continue
			}
			expr, err := constraint.Parse(comment.Text)
			if err != nil || platformConstraintTag(expr) {
				return true
			}
		}
	}
	return false
}

func platformConstraintTag(expr constraint.Expr) bool {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return slices.Contains(platformOSNames, e.Tag) || slices.Contains(platformArchNames, e.Tag)
	case *constraint.NotExpr:
		return platformConstraintTag(e.X)
	case *constraint.AndExpr:
		return platformConstraintTag(e.X) || platformConstraintTag(e.Y)
	case *constraint.OrExpr:
		return platformConstraintTag(e.X) || platformConstraintTag(e.Y)
	}
	return false
}
