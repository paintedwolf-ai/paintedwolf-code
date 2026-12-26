//go:build linux

package confine

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Denials inside a grant become mounts; denials Landlock already refuses do not.
func TestCompileFilesystemPlanMasksDenialsInsideGrants(t *testing.T) {
	proj := t.TempDir()
	ro := filepath.Join(proj, "vendor")
	testutil.FailErr(t, "mkdir vendor", os.Mkdir(ro, 0o755))
	cfg := t.TempDir()
	ws := filepath.Join(cfg, "workspaces", "w1")
	testutil.FailErr(t, "mkdir workspace", os.MkdirAll(ws, 0o755))

	var rules FilesystemRules
	rules.add(fsRule{op: opRead, allow: true, everywhere: true})
	rules.add(fsRule{op: opRead, matches: subpathMatches([]string{cfg}, FloorReadControlPlane)})
	rules.add(fsRule{op: opRead, allow: true, matches: subpathMatches([]string{ws}, "")})
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: literalMatches([]string{cfg}, "")})
	rules.add(fsRule{op: opWrite, allow: true, matches: append(subpathMatches([]string{proj}, ""),
		fsMatch{literal: "/dev/null"}, fsMatch{subpath: "/dev/fd"}, fsMatch{regex: "^/dev/ttys"})})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{
		{subpath: ro, layer: FloorBaseline},
		{subpath: "/nowhere/protected", layer: FloorProtected},
		{subpath: cfg, layer: FloorControlPlane, except: []string{ws}},
	}})
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{ws}, "")})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{{regex: "^/dev/disk", layer: FloorControlPlane}}})

	fs, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compile", err)
	want := linuxsandbox.Filesystem{
		WriteRoots: []string{proj, ws},
		ReadOnly:   []string{ro},
		Hidden:     []string{cfg},
		Restored:   []string{ws},
	}
	if got := sortedPlan(fs); !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %+v\nwant %+v", got, want)
	}
}

// A literal write grant names one entry: a file becomes a file rule, and a
// folder opens nothing beneath it, while a subtree grant opens the folder.
func TestCompileFilesystemPlanLiteralWriteNamesOneEntry(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "notes.txt")
	testutil.FailErr(t, "create file", os.WriteFile(file, nil, 0o600))
	folder := filepath.Join(base, "exact")
	tree := filepath.Join(base, "tree")
	for _, dir := range []string{folder, tree} {
		testutil.FailErr(t, "mkdir", os.Mkdir(dir, 0o700))
	}
	var rules FilesystemRules
	rules.add(fsRule{op: opWrite, allow: true, matches: literalMatches([]string{file, folder}, "")})
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{tree}, "")})
	fs, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compile", err)
	want := linuxsandbox.Filesystem{WriteRoots: []string{tree}, WriteFiles: []string{file}}
	if got := sortedPlan(fs); !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %+v\nwant %+v", got, want)
	}
}

// A literal write grant for an absent or unstatable path never widens to WriteRoots.
func TestCompileFilesystemPlanLiteralWriteDoesNotWidenOnFailedStat(t *testing.T) {
	base := t.TempDir()
	absent := filepath.Join(base, "new-file.txt")
	subtreeDir := filepath.Join(base, "subtree")

	var rules FilesystemRules
	rules.add(fsRule{op: opWrite, allow: true, matches: literalMatches([]string{absent}, "")})
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{subtreeDir}, "")})

	if os.Geteuid() != 0 {
		locked := filepath.Join(base, "locked")
		testutil.FailErr(t, "mkdir locked", os.Mkdir(locked, 0o700))
		unstatable := filepath.Join(locked, "secret")
		testutil.FailErr(t, "create unstatable", os.WriteFile(unstatable, nil, 0o600))
		testutil.FailErr(t, "chmod locked", os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		rules.add(fsRule{op: opWrite, allow: true, matches: literalMatches([]string{unstatable}, "")})
	}

	fs, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compile", err)
	want := linuxsandbox.Filesystem{
		WriteRoots: []string{subtreeDir},
		WriteFiles: []string{absent},
	}
	if got := sortedPlan(fs); !reflect.DeepEqual(got, want) {
		t.Fatalf("plan = %+v\nwant %+v", got, want)
	}
}

// A later grant for a masked path lifts the mask instead of restoring beneath it.
func TestCompileFilesystemPlanLiftsMaskForLaterGrant(t *testing.T) {
	proj := t.TempDir()
	inner := filepath.Join(proj, "docs")
	testutil.FailErr(t, "mkdir docs", os.Mkdir(inner, 0o755))
	var rules FilesystemRules
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{proj}, "")})
	rules.add(fsRule{op: opWrite, matches: subpathMatches([]string{inner}, FloorBaseline)})
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{inner}, "")})
	fs, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compile", err)
	if len(fs.ReadOnly) != 0 || len(fs.Restored) != 0 {
		t.Fatalf("lifted mask left mounts: %+v", fs)
	}
	if got := sortedPlan(fs).WriteRoots; !reflect.DeepEqual(got, []string{proj, inner}) {
		t.Fatalf("write roots = %v", got)
	}
}

// Loader files named at any depth are masked where they exist at launch.
func TestCompileFilesystemPlanNamesLoaderFilesAtAnyDepth(t *testing.T) {
	proj := t.TempDir()
	top := filepath.Join(proj, protectedpath.AgentsMDFileName)
	nested := filepath.Join(proj, "pkg", "agents.md")
	secondName := "SECOND.md"
	second := filepath.Join(proj, "pkg", secondName)
	gitIgnored := filepath.Join(proj, ".git", protectedpath.AgentsMDFileName)
	other := filepath.Join(proj, "pkg", "README.md")
	testutil.FailErr(t, "mkdir pkg", os.Mkdir(filepath.Dir(nested), 0o755))
	testutil.FailErr(t, "mkdir .git", os.Mkdir(filepath.Dir(gitIgnored), 0o755))
	for _, p := range []string{top, nested, second, gitIgnored, other} {
		testutil.FailErr(t, "write "+p, os.WriteFile(p, []byte("x"), 0o644))
	}
	if got := namedFilesBelow(proj, protectedpath.AgentsMDFileName, secondName); !reflect.DeepEqual(got, []string{top, second, nested}) {
		t.Fatalf("namedFilesBelow multi = %v, want %v", got, []string{top, second, nested})
	}
	fullInv := namedFilesBelowInventory(proj, agentPolicyWalkBudget, protectedpath.AgentsMDFileName)
	if !fullInv.Complete || fullInv.ReadDirs == 0 {
		t.Fatalf("full namedFilesBelowInventory = %+v, want Complete=true and ReadDirs>0", fullInv)
	}
	budgetInv := namedFilesBelowInventory(proj, 2, protectedpath.AgentsMDFileName)
	if budgetInv.Complete || budgetInv.ReadDirs == 0 {
		t.Fatalf("budget-exhausted namedFilesBelowInventory = %+v, want Complete=false and ReadDirs>0", budgetInv)
	}
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(proj, "locked")
		testutil.FailErr(t, "mkdir locked", os.Mkdir(unreadable, 0o755))
		testutil.FailErr(t, "chmod locked", os.Chmod(unreadable, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o755) })
		partialInv := namedFilesBelowInventory(proj, agentPolicyWalkBudget, protectedpath.AgentsMDFileName)
		if partialInv.Complete || partialInv.ReadDirs == 0 {
			t.Fatalf("unreadable-dir namedFilesBelowInventory = %+v, want Complete=false and ReadDirs>0", partialInv)
		}
		if !reflect.DeepEqual(partialInv.Files, []string{top, nested}) {
			t.Fatalf("partialInv.Files = %v, want accessible files %v", partialInv.Files, []string{top, nested})
		}
		testutil.FailErr(t, "restore chmod locked", os.Chmod(unreadable, 0o755))
	}
	var location protectedpath.AgentPolicyLocation
	for _, l := range protectedpath.AgentPolicyLocations() {
		if l.Name == protectedpath.AgentsMDFileName {
			location = l
		}
	}
	var rules FilesystemRules
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{proj}, "")})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{{subpath: proj, regex: location.NameRegex(), layer: FloorAgentPolicy}}})
	fs, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compile", err)
	if got := sortedPlan(fs).ReadOnly; !reflect.DeepEqual(got, []string{top, nested}) {
		t.Fatalf("read-only = %v, want both loader files outside .git", got)
	}

	rules = FilesystemRules{}
	rules.add(fsRule{op: opWrite, allow: true, matches: subpathMatches([]string{proj}, "")})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{{subpath: proj, regex: "^.*\\.secret$", layer: FloorBaseline}}})
	_, err = compileFilesystemPlan(rules)
	var unsupported *linuxsandbox.Unsupported
	if !errors.As(err, &unsupported) || unsupported.Code != linuxsandbox.UnsupportedFilesystemRule {
		t.Fatalf("unknown pattern: %v", err)
	}
}

// Mounted views resolve per-root policy files without cross-mapping between roots or misclassifying
// sources containing journal/, work/ and base/ subdirectories.
func TestCompileFilesystemPlanResolvesMountedViewLoaderFilesFromSourceRoots(t *testing.T) {
	srcA := t.TempDir()
	srcB := t.TempDir()
	for _, dir := range []string{
		filepath.Join(srcA, "shared"),
		filepath.Join(srcA, "only-a"),
		filepath.Join(srcA, "journal"),
		filepath.Join(srcA, "work"),
		filepath.Join(srcA, "base"),
		filepath.Join(srcA, ".git"),
		filepath.Join(srcB, "shared"),
		filepath.Join(srcB, "only-b"),
	} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o755))
	}
	for _, f := range []string{
		filepath.Join(srcA, "shared", protectedpath.AgentsMDFileName),
		filepath.Join(srcA, "only-a", protectedpath.AgentsMDFileName),
		filepath.Join(srcA, "work", protectedpath.AgentsMDFileName),
		filepath.Join(srcA, ".git", protectedpath.AgentsMDFileName),
		filepath.Join(srcB, "shared", protectedpath.AgentsMDFileName),
		filepath.Join(srcB, "only-b", protectedpath.AgentsMDFileName),
	} {
		testutil.FailErr(t, "write "+f, os.WriteFile(f, []byte("policy"), 0o644))
	}

	branchesBase := t.TempDir()
	branchRoot := filepath.Join(branchesBase, "wb-multi")
	mountA := filepath.Join(branchRoot, "mounts", "root-a")
	mountB := filepath.Join(branchRoot, "mounts", "root-b")
	backingDir := filepath.Join(branchRoot, ".meta", "backing")
	testutil.FailErr(t, "mkdir mountA", os.MkdirAll(filepath.Join(mountA, "mount-only"), 0o755))
	testutil.FailErr(t, "mkdir mountB", os.MkdirAll(mountB, 0o755))
	testutil.FailErr(t, "mkdir backing", os.MkdirAll(backingDir, 0o755))
	decoy := filepath.Join(mountA, "mount-only", protectedpath.AgentsMDFileName)
	testutil.FailErr(t, "write mount decoy", os.WriteFile(decoy, []byte("decoy"), 0o644))

	rules, err := filesystemRules(Confinement{
		Roots: []string{branchRoot},
		View: ViewBoundary{
			DeniedPaths:   []string{branchesBase, srcA, srcB, backingDir},
			ReopenedPaths: []string{mountA, mountB, branchRoot},
			Roots: []ViewRootBoundary{
				{RootID: "root-a", WorkspacePath: mountA, SourcePath: srcA},
				{RootID: "root-b", WorkspacePath: mountB, SourcePath: srcB},
			},
		},
	})
	testutil.FailErr(t, "multi-root filesystemRules", err)
	plan, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "multi-root compileFilesystemPlan", err)

	for _, want := range []string{
		filepath.Join(mountA, "shared", protectedpath.AgentsMDFileName),
		filepath.Join(mountA, "only-a", protectedpath.AgentsMDFileName),
		filepath.Join(mountA, "work", protectedpath.AgentsMDFileName),
		filepath.Join(mountB, "shared", protectedpath.AgentsMDFileName),
		filepath.Join(mountB, "only-b", protectedpath.AgentsMDFileName),
	} {
		if !containsPath(plan.ReadOnly, want) {
			t.Fatalf("plan.ReadOnly = %v, missing expected policy file %q", plan.ReadOnly, want)
		}
	}
	for _, unwanted := range []string{
		filepath.Join(mountB, "only-a", protectedpath.AgentsMDFileName),
		filepath.Join(mountA, "only-b", protectedpath.AgentsMDFileName),
		filepath.Join(mountA, ".git", protectedpath.AgentsMDFileName),
		decoy,
	} {
		if containsPath(plan.ReadOnly, unwanted) {
			t.Fatalf("plan.ReadOnly = %v, unexpectedly contains %q", plan.ReadOnly, unwanted)
		}
	}

}

// A mounted view's policy files come from its effective inventory: parent layer additions and
// deletions, view-private creations, renames and unlinks, with one trunk scan across launches.
func TestCompileFilesystemPlanReadsMountedViewPolicyFilesFromItsInventory(t *testing.T) {
	branchesBase := t.TempDir()
	trunkDir := t.TempDir()
	for _, d := range []string{"trunk-keep", "trunk-parent-del", "trunk-priv-unlink", "renamed"} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(filepath.Join(trunkDir, d), 0o755))
	}
	testutil.FailErr(t, "write trunk-keep", os.WriteFile(filepath.Join(trunkDir, "trunk-keep", protectedpath.AgentsMDFileName), []byte("keep"), 0o644))
	testutil.FailErr(t, "write trunk-parent-del", os.WriteFile(filepath.Join(trunkDir, "trunk-parent-del", protectedpath.AgentsMDFileName), []byte("del"), 0o644))
	testutil.FailErr(t, "write trunk-priv-unlink", os.WriteFile(filepath.Join(trunkDir, "trunk-priv-unlink", protectedpath.AgentsMDFileName), []byte("unlink"), 0o644))
	testutil.FailErr(t, "write draft.txt", os.WriteFile(filepath.Join(trunkDir, "draft.txt"), []byte("draft"), 0o644))

	parentLayer := layeredfs.NewMemoryParentLayer("parent-1")
	parentBacking := filepath.Join(t.TempDir(), "parent-agents.md")
	testutil.FailErr(t, "write parent backing", os.WriteFile(parentBacking, []byte("parent"), 0o644))
	parentLayer.SetEntry(layeredfs.QualifiedPath{RootID: "proj", Rel: "parent-dir"}, layeredfs.ParentEntry{Kind: layeredfs.EntryDirectory, Mode: 0o755})
	parentLayer.SetEntry(layeredfs.QualifiedPath{RootID: "proj", Rel: "parent-dir/" + protectedpath.AgentsMDFileName}, layeredfs.ParentEntry{
		Kind: layeredfs.EntryRegular, Mode: 0o644, Size: 6, BackingAbs: parentBacking,
	})
	parentLayer.SetEntry(layeredfs.QualifiedPath{RootID: "proj", Rel: "trunk-parent-del/" + protectedpath.AgentsMDFileName}, layeredfs.ParentEntry{
		Kind: layeredfs.EntryAbsent,
	})

	core, err := layeredfs.New(layeredfs.Config{
		ViewID:       "view-effective-policy",
		BackingDir:   t.TempDir(),
		Roots:        []layeredfs.RootSpec{{ID: "proj", Label: "proj", TrunkPath: trunkDir, IsPrimary: true}},
		ParentLayers: []layeredfs.ParentLayer{parentLayer},
	})
	testutil.FailErr(t, "layeredfs.New", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.Mkdir(layeredfs.QualifiedPath{RootID: "proj", Rel: "private-dir"}, 0o755)
	testutil.FailErr(t, "Mkdir private-dir", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "proj", Rel: "private-dir/" + protectedpath.AgentsMDFileName}, []byte("priv"), 0o644)
	testutil.FailErr(t, "WriteFile private AGENTS.md", err)
	testutil.FailErr(t, "Rename draft -> renamed/AGENTS.md", core.Rename(
		layeredfs.QualifiedPath{RootID: "proj", Rel: "draft.txt"},
		layeredfs.QualifiedPath{RootID: "proj", Rel: "renamed/" + protectedpath.AgentsMDFileName},
	))
	testutil.FailErr(t, "Unlink trunk-priv-unlink/AGENTS.md", core.Unlink(layeredfs.QualifiedPath{RootID: "proj", Rel: "trunk-priv-unlink/" + protectedpath.AgentsMDFileName}, false))
	core.ResetStepStats()

	mountSingle := filepath.Join(branchesBase, "wb-single", "mount")
	testutil.FailErr(t, "mkdir mountSingle", os.MkdirAll(mountSingle, 0o755))
	compileWithInventory := func() (linuxsandbox.Filesystem, layeredfs.PolicyFileInventory) {
		inv := core.PolicyInventory("proj", protectedpath.AgentsMDFileName)
		if inv.ReadDirs != 0 || inv.Complete || inv.Generation == 0 {
			t.Fatalf("core.PolicyInventory = %+v, want ReadDirs=0, Complete=false, Generation>0", inv)
		}
		r, err := filesystemRules(Confinement{
			Roots: []string{mountSingle},
			View: ViewBoundary{
				DeniedPaths:   []string{branchesBase, trunkDir},
				ReopenedPaths: []string{mountSingle},
				Roots: []ViewRootBoundary{{
					RootID:        "proj",
					WorkspacePath: mountSingle,
					SourcePath:    trunkDir,
					Inventory: PolicyFileInventory{
						Files:      inv.Files,
						Removed:    inv.Removed,
						Complete:   inv.Complete,
						Generation: inv.Generation,
						ReadDirs:   inv.ReadDirs,
					},
				}},
			},
		})
		testutil.FailErr(t, "effective filesystemRules", err)
		p, err := compileFilesystemPlan(r)
		testutil.FailErr(t, "effective compileFilesystemPlan", err)
		if got := lastPlanReadDirs.Load(); got != 0 {
			t.Fatalf("compileFilesystemPlan performed %d OS ReadDir calls on mounted view, want 0", got)
		}
		return p, inv
	}

	effPlan, inv1 := compileWithInventory()
	if st := core.Stats(); st.LowerDirReads != 0 || st.LowerLookups != 0 {
		t.Fatalf("PolicyInventory touched lower provider: %+v", st)
	}
	for _, rel := range []string{
		"parent-dir/" + protectedpath.AgentsMDFileName,
		"private-dir/" + protectedpath.AgentsMDFileName,
		"renamed/" + protectedpath.AgentsMDFileName,
	} {
		want := filepath.Join(mountSingle, filepath.FromSlash(rel))
		if !containsPath(effPlan.ReadOnly, want) {
			t.Fatalf("effPlan.ReadOnly = %v, missing %q", effPlan.ReadOnly, want)
		}
	}
	for _, rel := range []string{
		"trunk-parent-del/" + protectedpath.AgentsMDFileName,
		"trunk-priv-unlink/" + protectedpath.AgentsMDFileName,
	} {
		if !containsPath(inv1.Removed, rel) {
			t.Fatalf("inv1.Removed = %v, missing deleted/unlinked %q", inv1.Removed, rel)
		}
		unwanted := filepath.Join(mountSingle, filepath.FromSlash(rel))
		if containsPath(effPlan.ReadOnly, unwanted) {
			t.Fatalf("effPlan.ReadOnly = %v, still contains deleted/unlinked %q", effPlan.ReadOnly, unwanted)
		}
	}
	wantFloor := linuxsandbox.NamedFloor{Below: mountSingle, Name: protectedpath.AgentsMDFileName}
	hasFloor := false
	for _, nf := range effPlan.ReadOnlyNames {
		if nf == wantFloor {
			hasFloor = true
			break
		}
	}
	if !hasFloor {
		t.Fatalf("effPlan.ReadOnlyNames = %v, missing enforcement-time floor %+v for trunk/future policy files", effPlan.ReadOnlyNames, wantFloor)
	}

	// First-launch and subsequent-launch bounds: neither preparation nor launch walks the host
	// trunk (ReadDirs == 0), Generation advances on view-private mutation, and new view-private
	// policy files are immediately included while late trunk policy files are protected by ReadOnlyNames.
	lateTrunkFile := filepath.Join(trunkDir, "late-trunk", protectedpath.AgentsMDFileName)
	testutil.FailErr(t, "mkdir late-trunk", os.MkdirAll(filepath.Dir(lateTrunkFile), 0o755))
	testutil.FailErr(t, "write late-trunk AGENTS.md", os.WriteFile(lateTrunkFile, []byte("late"), 0o644))
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "proj", Rel: protectedpath.AgentsMDFileName}, []byte("root-priv"), 0o644)
	testutil.FailErr(t, "WriteFile private-2", err)

	secondPlan, inv2 := compileWithInventory()
	if inv2.Generation <= inv1.Generation {
		t.Fatalf("inv2.Generation = %d, want > inv1.Generation (%d)", inv2.Generation, inv1.Generation)
	}
	if !containsPath(secondPlan.ReadOnly, filepath.Join(mountSingle, protectedpath.AgentsMDFileName)) {
		t.Fatalf("secondPlan.ReadOnly = %v, missing new view-private root AGENTS.md", secondPlan.ReadOnly)
	}
	if containsPath(secondPlan.ReadOnly, filepath.Join(mountSingle, "late-trunk", protectedpath.AgentsMDFileName)) {
		t.Fatalf("secondPlan.ReadOnly = %v, unexpectedly walked trunk on launch", secondPlan.ReadOnly)
	}
}

// The rendered plan carries the engine's namespaces and refuses modes the
// helper cannot express.
func TestRenderProfileBuildsDenyProxyAndBrowserPlans(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	proj := t.TempDir()
	raw, err := renderProfile(Confinement{Roots: []string{proj}, Network: NetworkDeny, EgressOff: EgressOffOverride}, sbplProfile{})
	testutil.FailErr(t, "render deny plan", err)
	plan, err := linuxsandbox.DecodePlan([]byte(raw))
	testutil.FailErr(t, "decode", err)
	for _, kind := range linuxsandbox.NamespaceKinds() {
		if plan.Attest.HostNamespaces[kind] == "" {
			t.Fatalf("plan lacks host namespace %s: %+v", kind, plan.Attest)
		}
	}
	if !containsPath(plan.Filesystem.WriteRoots, proj) {
		t.Fatalf("plan write roots %v lack the project", plan.Filesystem.WriteRoots)
	}
	if plan.Network.Mode != linuxsandbox.NetworkDeny {
		t.Fatalf("network mode %q", plan.Network.Mode)
	}

	raw, err = renderProfile(Confinement{Roots: []string{proj}, Network: NetworkProxyOnly, ProxyAddr: "127.0.0.1:1"}, sbplProfile{})
	testutil.FailErr(t, "proxy-only plan", err)
	proxied, err := linuxsandbox.DecodePlan([]byte(raw))
	testutil.FailErr(t, "decode proxy-only plan", err)
	if proxied.Network.Mode != linuxsandbox.NetworkProxyOnly || proxied.Network.ProxyAddr != "127.0.0.1:1" {
		t.Fatalf("proxy-only plan network %+v", proxied.Network)
	}
	raw, err = renderProfile(Confinement{Roots: []string{proj}, Network: NetworkDeny, Browser: true, LoopbackConnect: true}, sbplProfile{})
	testutil.FailErr(t, "browser plan", err)
	browser, err := linuxsandbox.DecodePlan([]byte(raw))
	testutil.FailErr(t, "decode browser plan", err)
	if !browser.Network.Browser || !browser.Network.Listen || !browser.Network.LoopbackConnect {
		t.Fatalf("browser plan network %+v", browser.Network)
	}
}

func TestNetworkPlanMirrorsBoundaryDerivations(t *testing.T) {
	t.Parallel()
	direct := networkPlan(Confinement{Network: NetworkDirectIP, DirectIPPermits: []DirectIPPermit{{Protocol: "tcp", Port: 443}}})
	if !direct.Listen || !direct.LoopbackConnect || len(direct.DirectIPPermits) != 1 || direct.Mode != linuxsandbox.NetworkDirectIP {
		t.Fatalf("direct plan: %+v", direct)
	}
	deny := networkPlan(Confinement{Network: NetworkDeny, LocalListen: true, LocalListenPorts: []uint16{8080},
		SocketGrants: []SocketGrant{{ApprovedPath: "/run/a", ResolvedPath: "/run/a"}}})
	if deny.LoopbackConnect || !deny.Listen || !reflect.DeepEqual(deny.ListenPorts, []uint16{8080}) || !reflect.DeepEqual(deny.SocketGrants, []linuxsandbox.SocketGrant{{Path: "/run/a", FD: linuxsandbox.SocketReferenceFD}}) {
		t.Fatalf("deny plan: %+v", deny)
	}
}

func sortedPlan(fs linuxsandbox.Filesystem) linuxsandbox.Filesystem {
	plan := linuxsandbox.Plan{Version: linuxsandbox.PlanVersion, Filesystem: fs}
	raw, _ := plan.Encode()
	decoded, _ := linuxsandbox.DecodePlan(raw)
	return decoded.Filesystem
}

func containsPath(list []string, want string) bool {
	for _, p := range list {
		if PathEqual(p, want) {
			return true
		}
	}
	return false
}

// A draft is editor state; an ordinary Linux launch retains its declared roots.
func TestLinuxDraftFileKeepsOrdinaryWriteRoot(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "saved draft base", os.WriteFile(filepath.Join(root, "draft.txt"), []byte("one\ntwo\n"), 0600))
	rules, err := filesystemRules(Confinement{Roots: []string{root}})
	testutil.FailErr(t, "ordinary draft-path rules", err)
	plan, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "ordinary Linux launch plan", err)
	found := false
	for _, path := range plan.WriteRoots {
		if path == root {
			found = true
		}
	}
	if !found {
		t.Fatalf("project write root lost: %+v", plan)
	}
}

// UseDelegatedEndpointsForTest stands a fixture socket in for a delegated
// service endpoint, which tests cannot create at its operating-system path.
func UseDelegatedEndpointsForTest(t *testing.T, endpoints []linuxsandbox.DelegatedEndpoint) {
	t.Helper()
	previous := delegatedEndpoints
	delegatedEndpoints = endpoints
	t.Cleanup(func() { delegatedEndpoints = previous })
}

func TestLinuxCredentialStorePlanAdmitsDBusSocketAndKeyringsReadOnly(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf"))

	stores := OSCredentialStores{
		Paths:    []string{"~/.local/share/keyrings/", "~/.local/share/kwalletd/"},
		Readable: []string{"~/.local/share/keyrings/", "~/.local/share/kwalletd/"},
	}
	t.Cleanup(installKeyMaterial(t, KeyMaterial{Paths: []string{"~/.ssh/", "~/.local/share/keyrings/", "~/.local/share/kwalletd/"}, OSStores: stores}))

	keyringsDir := filepath.Join(home, ".local", "share", "keyrings")
	kwalletDir := filepath.Join(home, ".local", "share", "kwalletd")
	sshDir := filepath.Join(home, ".ssh")
	for _, dir := range []string{keyringsDir, kwalletDir, sshDir} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}

	shortDir, err := os.MkdirTemp("/tmp", "pw-dbus-") //nolint:usetesting // Socket path must fit sun_path.
	testutil.FailErr(t, "mkdir short socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
	shortDir = fspath.CanonicalPath(shortDir)
	busSock := filepath.Join(shortDir, "bus")
	ln, err := net.Listen("unix", busSock)
	testutil.FailErr(t, "listen bus", err)
	defer func() { _ = ln.Close() }()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busSock)

	proj := fspath.CanonicalPath(t.TempDir())
	base := Confinement{Roots: []string{proj}, Network: NetworkDeny, EgressOff: EgressOffOverride}
	rawBase, err := renderProfile(base, sbplProfile{})
	testutil.FailErr(t, "render base plan", err)
	planBase, err := linuxsandbox.DecodePlan([]byte(rawBase))
	testutil.FailErr(t, "decode base plan", err)
	if len(planBase.Network.SocketGrants) != 0 || planBase.Network.CredentialReadPolicy != nil {
		t.Fatalf("base plan admitted credential IPC: %+v", planBase.Network)
	}
	for _, dir := range []string{keyringsDir, kwalletDir, sshDir} {
		if !containsPath(planBase.Filesystem.Hidden, dir) {
			t.Fatalf("base plan did not hide %s: %v", dir, planBase.Filesystem.Hidden)
		}
	}

	withCred := base
	withCred.CredentialStore = true
	withCred, release, err := prepareCredentialSocket(withCred)
	testutil.FailErr(t, "retain credential bus", err)
	defer release()
	rawCred, err := renderProfile(withCred, sbplProfile{})
	testutil.FailErr(t, "render credential_store plan", err)
	planCred, err := linuxsandbox.DecodePlan([]byte(rawCred))
	testutil.FailErr(t, "decode credential_store plan", err)
	if len(planCred.Network.SocketGrants) != 1 || planCred.Network.SocketGrants[0].Path != busSock || !planCred.Network.SocketGrants[0].CredentialRead || planCred.Network.CredentialReadPolicy == nil {
		t.Fatalf("credential_store plan lacks retained read mediation: %+v", planCred.Network)
	}
	for _, dir := range []string{keyringsDir, kwalletDir} {
		if containsPath(planCred.Filesystem.Hidden, dir) {
			t.Fatalf("credential_store plan still hid %s: %v", dir, planCred.Filesystem.Hidden)
		}
		if verdict := BoundaryOf(&withCred).Filesystem.Verdict(AccessWrite, filepath.Join(dir, "fixture")); verdict.Allowed {
			t.Fatalf("credential_store boundary admitted a credential write below %s", dir)
		}
	}
	if !containsPath(planCred.Filesystem.Hidden, sshDir) {
		t.Fatalf("credential_store plan did not keep ~/.ssh hidden: %v", planCred.Filesystem.Hidden)
	}
}

// The plan cannot refuse one loopback port, so a boundary naming one fails closed rather than
// running without it.
func TestLinuxPlanRefusesADeniedLoopbackPort(t *testing.T) {
	_, err := renderProfile(Confinement{Roots: []string{t.TempDir()}, View: ViewBoundary{DeniedLoopbackPorts: []uint16{2049}}}, sbplProfile{})
	var unsupported *linuxsandbox.Unsupported
	if !errors.As(err, &unsupported) || unsupported.Code != linuxsandbox.UnsupportedNetworkGrant {
		t.Fatalf("err = %v", err)
	}
}

func TestLinuxPlanHidesViewStorage(t *testing.T) {
	root, storage := t.TempDir(), t.TempDir()
	rules, err := filesystemRules(Confinement{Roots: []string{root}, View: ViewBoundary{DeniedPaths: []string{storage}}})
	testutil.FailErr(t, "filesystemRules failed", err)
	plan, err := compileFilesystemPlan(rules)
	testutil.FailErr(t, "compileFilesystemPlan failed", err)
	for _, hidden := range plan.Hidden {
		if hidden == resolveEach([]string{storage})[0] {
			return
		}
	}
	t.Fatalf("storage is not hidden: %v", plan.Hidden)
}

// A denied tree inside a denied tree has nothing to cover, unless a restored path brought it back.
func TestLinuxPlanMasksANestedDenialOnlyWhereItExists(t *testing.T) {
	pc := &planCompiler{
		readOnly: map[string]bool{},
		hidden:   map[string]bool{"/state": true, "/state/branches": true, "/state/back/storage": true},
		restored: map[string]bool{"/state/back": true},
	}
	for path, want := range map[string]bool{"/state": false, "/state/branches": true, "/state/back/storage": false} {
		if got := pc.concealed(filepath.Dir(path)); got != want {
			t.Fatalf("concealed parent of %s = %v", path, got)
		}
	}
}

func TestLinuxLineageMarkerLifetimeAcrossForcedGC(t *testing.T) {
	if hasLineageMarker() {
		t.Skip("lineage.ChildFD is already open in test process")
	}
	if child, err := dupLineageMarkerForChild(); err != nil || child != nil {
		t.Fatalf("dupLineageMarkerForChild without marker = (%v, %v), want (nil, nil)", child, err)
	}

	r, w, err := os.Pipe()
	testutil.FailErr(t, "os.Pipe", err)
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()

	testutil.FailErr(t, "dup2 to lineage.ChildFD", unix.Dup2(int(w.Fd()), lineage.ChildFD))
	t.Cleanup(func() { _ = syscall.Close(lineage.ChildFD) })

	if !hasLineageMarker() {
		t.Fatal("hasLineageMarker() = false, want true")
	}
	runtime.GC()
	runtime.GC()
	if !hasLineageMarker() {
		t.Fatal("lineage.ChildFD closed after forced GC following hasLineageMarker")
	}

	child, err := dupLineageMarkerForChild()
	testutil.FailErr(t, "dupLineageMarkerForChild", err)
	if child == nil {
		t.Fatal("dupLineageMarkerForChild() = nil, want duplicate *os.File")
	}
	dupFD := int(child.Fd())
	if dupFD == lineage.ChildFD {
		t.Fatalf("dupFD = %d, must be distinct from lineage.ChildFD (%d)", dupFD, lineage.ChildFD)
	}
	dupFlags, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0)
	testutil.FailErr(t, "F_GETFD on dupFD", err)
	if dupFlags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("dupFD flags = %#x, want FD_CLOEXEC set", dupFlags)
	}
	parentFlags, err := unix.FcntlInt(uintptr(lineage.ChildFD), unix.F_GETFD, 0)
	testutil.FailErr(t, "F_GETFD on lineage.ChildFD", err)
	if parentFlags&unix.FD_CLOEXEC != 0 {
		t.Fatalf("lineage.ChildFD flags = %#x, want FD_CLOEXEC clear", parentFlags)
	}

	runtime.GC()
	runtime.GC()
	runtime.KeepAlive(child)
	if _, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); err != nil {
		t.Fatalf("dupFD closed while still retained: %v", err)
	}
	if !hasLineageMarker() {
		t.Fatal("lineage.ChildFD closed while child duplicate was retained")
	}

	testutil.FailErr(t, "close child duplicate", child.Close())
	if _, err := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("dupFD F_GETFD after Close = %v, want EBADF", err)
	}
	runtime.GC()
	runtime.GC()
	if !hasLineageMarker() {
		t.Fatal("lineage.ChildFD closed after child duplicate Close + forced GC")
	}

	// Inner helper release boundary closes lineage.ChildFD once without wrapping it.
	if hasLineageMarker() {
		testutil.FailErr(t, "release lineage.ChildFD", syscall.Close(lineage.ChildFD))
	}
	if hasLineageMarker() {
		t.Fatal("hasLineageMarker() = true after release, want false")
	}
	if _, err := unix.FcntlInt(uintptr(lineage.ChildFD), unix.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("lineage.ChildFD F_GETFD after release = %v, want EBADF", err)
	}
	runtime.GC()
	runtime.GC()
}
