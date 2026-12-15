package toolexecution

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func rootsCtx(paths ...string) tools.ToolContext {
	roots := make([]projectroot.RootRef, 0, len(paths))
	for i, p := range paths {
		roots = append(roots, projectroot.RootRef{
			ID:        "r" + string(rune('1'+i)),
			Label:     "l" + string(rune('1'+i)),
			Path:      p,
			IsPrimary: i == 0,
		})
	}
	return tools.ToolContext{
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "r1"},
	}
}

func TestHostWriteRootPrefersWorkerBranch(t *testing.T) {
	tctx := rootsCtx("/proj/a", "/proj/b")
	if got := tools.HostWriteRoot(tctx); got != "/proj/a" {
		t.Fatalf("HostWriteRoot without branch = %q, want the active root", got)
	}
	tctx.Source.WorkerBranchRoot = "/branches/job1"
	if got := tools.HostWriteRoot(tctx); got != "/branches/job1" {
		t.Fatalf("HostWriteRoot with branch = %q, want the worker branch", got)
	}
}

// A write worker can mutate its branch without an absolute write path back
// into the user's live roots.
func TestConfineRootsWorkerBranchIsExclusive(t *testing.T) {
	tctx := rootsCtx("/proj/a")
	tctx.Source.WorkerBranchRoot = "/branches/job1"
	got := tools.ConfineRootsForAction(tctx)
	if !slices.Equal(got, []string{"/branches/job1"}) {
		t.Fatalf("roots = %v, want only the worker branch", got)
	}
}

// A read-scoped worker stays on the project tree but no worker's branch is its
// to read; an ordinary session excludes nothing.
// Several roots each own a directory in the branch, and each carries policy the
// floor and the native write review must recognize.
func TestConfineRootsNameEveryRootInAMultiRootBranch(t *testing.T) {
	tctx := rootsCtx("/proj/a", "/proj/b")
	tctx.Source.WorkerBranchRoot = "/branches/job1"
	got := tools.ConfineRootsForAction(tctx)
	if len(got) != 3 || got[0] != "/branches/job1" {
		t.Fatalf("roots = %v, want the branch and one directory per root", got)
	}
	for _, root := range got[1:] {
		if _, ok := confine.AgentPolicyPath(root+"/.paintedwolf/approvals.yaml", got...); !ok {
			t.Errorf("%s: project approvals not classified as agent policy", root)
		}
		if _, ok := confine.AgentPolicyPath(root+"/.agents/skills/x/SKILL.md", got...); !ok {
			t.Errorf("%s: project skill not classified as agent policy", root)
		}
	}
}

func TestReadWorkerConfineDeniesWorkerBranches(t *testing.T) {
	tctx := rootsCtx("/proj/a")
	if got := tools.ActionConfineInputsForContext(tctx, nil).ReadDenyPaths; len(got) != 0 {
		t.Fatalf("session read deny paths = %v, want none", got)
	}
	tctx.Identity.WorkerJobID = "job1"
	want := confine.WorkerReadDenyRoots(false)
	if got := tools.ActionConfineInputsForContext(tctx, nil).ReadDenyPaths; !slices.Equal(got, want) {
		t.Fatalf("read worker deny paths = %v, want %v", got, want)
	}
}

func TestWorkerConfineDeniesPrimarySourceReads(t *testing.T) {
	tctx := rootsCtx("/proj/a", "/proj/b")
	tctx.Source.WorkerBranchRoot = "/proj/a/.paintedwolf/overlays/job1"
	tctx.Source.WorkerSourceRoots = []string{"/proj/a", "/proj/b"}
	tctx.Files.ReadRoots = []string{"/managed/skill"}
	inputs := tools.ActionConfineInputsForContext(tctx, nil)
	wantDeny := append(confine.WorkerReadDenyRoots(true), tctx.Source.WorkerSourceRoots...)
	if !slices.Equal(inputs.ReadDenyPaths, wantDeny) {
		t.Fatalf("read deny paths = %v, want %v", inputs.ReadDenyPaths, wantDeny)
	}
	request := hitl.ActionConfineRequest(inputs)
	if !slices.Equal(request.ReadDenyPaths, wantDeny) {
		t.Fatalf("request read deny paths = %v, want %v", request.ReadDenyPaths, wantDeny)
	}
	wantReadRoots := []string{"/managed/skill", tctx.Source.WorkerBranchRoot}
	if !slices.Equal(inputs.ReadRoots, wantReadRoots) || !slices.Equal(request.ReadRoots, wantReadRoots) {
		t.Fatalf("read allow-backs inputs=%v request=%v want=%v", inputs.ReadRoots, request.ReadRoots, wantReadRoots)
	}
}

func TestConfineRootsIncludeEveryAttachedRoot(t *testing.T) {
	got := tools.ConfineRootsForAction(rootsCtx("/proj/a", "/proj/b", "/proj/c"))
	for _, want := range []string{"/proj/a", "/proj/b", "/proj/c"} {
		if !slices.Contains(got, want) {
			t.Fatalf("roots = %v, want %q present", got, want)
		}
	}
}

// Model-supplied cwd symlinks cannot expand resolved write roots.
func TestConfineRootsUnaffectedByModelCwdSymlink(t *testing.T) {
	proj := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(proj, "docs-build")
	testutil.FailErr(t, "symlink", os.Symlink(outside, link))

	tctx := rootsCtx(proj)
	writeRoots, err := confine.WriteRootsForBoundary(tools.ConfineRootsForAction(tctx), nil, "")
	testutil.FailErr(t, "admit write roots", err)

	resolvedOutside, err := filepath.EvalSymlinks(outside)
	testutil.FailErr(t, "eval outside", err)
	for _, r := range writeRoots {
		if r == resolvedOutside {
			t.Fatalf("write roots %v contain the symlink target %q — a repo symlink widened the jail", writeRoots, resolvedOutside)
		}
	}

	// The union ignores tool arguments, so it is identical without the symlink.
	testutil.FailErr(t, "remove link", os.Remove(link))
	after, err := confine.WriteRootsForBoundary(tools.ConfineRootsForAction(tctx), nil, "")
	testutil.FailErr(t, "admit unchanged roots", err)
	if !slices.Equal(writeRoots, after) {
		t.Fatalf("write roots changed with the symlink removed: %v vs %v", writeRoots, after)
	}
}

// An in-project symlink that resolves outside the project (bazel-bin, pnpm store
// links) stays a usable cwd. Cwd containment is lexical; the union bounds writes.
func TestSymlinkedCwdStaysUsable(t *testing.T) {
	proj := t.TempDir()
	cache := t.TempDir()
	testutil.FailErr(t, "symlink", os.Symlink(cache, filepath.Join(proj, "bazel-bin")))

	tctx := rootsCtx(proj)
	roots := tools.ConfineRootsForAction(tctx)
	if !slices.Contains(roots, proj) {
		t.Fatalf("roots = %v, want the project root", roots)
	}
	// The union does not grow. The active root appears as both host-selected and
	// attached; resolveWriteRoots collapses the duplicate.
	for _, r := range roots {
		if r != proj {
			t.Fatalf("roots = %v, want no path other than the project root; got %q", roots, r)
		}
	}
	writeRoots, err := confine.WriteRootsForBoundary(roots, nil, "")
	testutil.FailErr(t, "admit cwd roots", err)
	if slices.Contains(writeRoots, mustEval(t, cache)) {
		t.Fatalf("write roots must not contain the symlink target %q", cache)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	testutil.FailErr(t, "eval "+p, err)
	return r
}

// The gate's Contained stamp and the executor's DefaultConfinement both read the
// union, so one ToolContext yields one set.
func TestConfineRootsDeterministicForSameContext(t *testing.T) {
	tctx := rootsCtx("/proj/a", "/proj/b")
	tctx.Source.WorkerBranchRoot = "/branches/job1"
	if a, b := tools.ConfineRootsForAction(tctx), tools.ConfineRootsForAction(tctx); !slices.Equal(a, b) {
		t.Fatalf("not deterministic: %v vs %v", a, b)
	}
}

func TestConfineRootsSkipsBlankPaths(t *testing.T) {
	tctx := rootsCtx("/proj/a", "   ")
	got := tools.ConfineRootsForAction(tctx)
	for _, r := range got {
		if r == "" || r == "   " {
			t.Fatalf("roots = %v, want blanks dropped", got)
		}
	}
}

// Structurally unsafe roots are corrected rather than reported as human denials;
// the lane code rides as data.
func TestValidateRootsForActionPublishRegisteredCode(t *testing.T) {
	for name, reject := range map[string]*toolrejection.ToolReject{
		"attached": tools.ValidateAttachedRootsForAction([]string{"relative"}),
		"granted":  tools.ValidateGrantedRootsForAction([]string{"relative"}),
	} {
		if reject == nil || reject.Code != policycode.SandboxCapabilityRequestInvalid {
			t.Fatalf("%s reject = %+v, want SANDBOX_CAPABILITY_REQUEST_INVALID", name, reject)
		}
		if reject.Data["reason"] != confine.WriteRootCodeNotAbsolute {
			t.Fatalf("%s reject data = %+v, want reason %q", name, reject.Data, confine.WriteRootCodeNotAbsolute)
		}
	}
}

func TestValidateAttachedRootsForActionAdmitsAncestorsAndRefusesProtectedRoots(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	cfgRoot, err := configdir.Root()
	testutil.FailErr(t, "resolve configdir root", err)
	previousKeys := confine.SetKeyMaterialPathsSource(func() []string { return []string{"~/.ssh/"} })
	t.Cleanup(func() { confine.SetKeyMaterialPathsSource(previousKeys) })

	cases := []struct {
		name       string
		dir        string
		wantCode   string
		wantReason string
	}{
		{
			name: "home",
			dir:  home,
		},
		{
			name: "dot-config",
			dir:  filepath.Join(home, ".config"),
		},
		{
			name:       "dot-ssh",
			dir:        filepath.Join(home, ".ssh"),
			wantCode:   "SANDBOX_CAPABILITY_REQUEST_INVALID",
			wantReason: confine.WriteRootCodeSecretStore,
		},
		{
			name:       "configdir-root",
			dir:        cfgRoot,
			wantCode:   "SANDBOX_CAPABILITY_REQUEST_INVALID",
			wantReason: confine.WriteRootCodeSecretStore,
		},
	}

	reg := projecttest.NewRegistry(t)
	for _, tc := range cases {
		testutil.FailErr(t, "mkdir "+tc.name, os.MkdirAll(tc.dir, 0o700))
		p, err := projecttest.CreateWithRoot(t.Context(), reg, tc.dir)
		if err != nil {
			t.Fatalf("%s: project registration should succeed, got %v", tc.name, err)
		}
		reject := tools.ValidateAttachedRootsForAction([]string{tc.dir})
		if tc.wantCode == "" {
			if len(project.RootPaths(p)) != 1 || reject != nil {
				t.Fatalf("%s: ancestor admission = %v, rejection = %+v", tc.name, project.RootPaths(p), reject)
			}
			continue
		}
		if paths := project.RootPaths(p); len(paths) != 0 {
			t.Fatalf("%s: agent root paths = %v, want none for an editor-only root", tc.name, paths)
		}
		if reject == nil {
			t.Fatalf("%s: expected ValidateAttachedRootsForAction to refuse %q", tc.name, tc.dir)
		}
		if reject.Code.String() != tc.wantCode || reject.Data["reason"] != tc.wantReason {
			t.Fatalf("%s: reject = %+v, want code=%q reason=%q", tc.name, reject, tc.wantCode, tc.wantReason)
		}
	}

	if _, err := projecttest.CreateWithRoot(t.Context(), reg, string(filepath.Separator)); err != nil {
		t.Fatalf("filesystem root project registration should succeed, got %v", err)
	}
	if reject := tools.ValidateAttachedRootsForAction([]string{string(filepath.Separator)}); reject != nil {
		t.Fatalf("filesystem root reject = %+v", reject)
	}
}

func TestApplyPreInvokeBoundaryOSCredentialStores(t *testing.T) {
	bundled, err := detectionpack.BundledOSCredentialStores()
	testutil.FailErr(t, "load bundled OS credential stores", err)
	if len(bundled.Paths) == 0 || len(bundled.Readable) == 0 {
		t.Fatalf("bundled OS credential stores unexpectedly empty: %+v", bundled)
	}
	declared := confine.OSCredentialStores{Paths: bundled.Paths, Readable: bundled.Readable}
	root := fspath.CanonicalPath(t.TempDir())

	runBoundary := func(t *testing.T, stores *confine.OSCredentialStores, grant bool) (gateReq, spawnReq confine.Request) {
		t.Helper()
		executor := NewExecutor(nil, nil, "")
		if stores != nil {
			executor.Boundary.SetOSCredentialStores(*stores)
		}
		_, returnedTC, _, err := executor.applyPreInvokeBoundary(
			t.Context(),
			"read",
			"coordinator",
			map[string]any{},
			rootsCtx(root),
		)
		testutil.FailErr(t, "applyPreInvokeBoundary", err)
		if grant {
			returnedTC.Execution.CredentialStore = true
		}
		gateReq = executor.Boundary.actionConfineRequest(t.Context(), returnedTC)
		spawnInputs := tools.ActionConfineInputsForContext(
			returnedTC,
			executor.Boundary.overlayWriteRoots(t.Context(), returnedTC),
		)
		spawnReq = hitl.ActionConfineRequest(spawnInputs)
		return gateReq, spawnReq
	}

	// Portable routing checks (unconditional on all hosts).
	t.Run("boot-loaded declared stores traverse applyPreInvokeBoundary to both gate and spawn", func(t *testing.T) {
		gateReq, spawnReq := runBoundary(t, &declared, false)
		for name, req := range map[string]confine.Request{"gate": gateReq, "spawn": spawnReq} {
			if !slices.Equal(req.OSCredentialStores.Paths, declared.Paths) {
				t.Fatalf("%s req.OSCredentialStores.Paths = %v, want %v", name, req.OSCredentialStores.Paths, declared.Paths)
			}
			if !slices.Equal(req.OSCredentialStores.Readable, declared.Readable) {
				t.Fatalf("%s req.OSCredentialStores.Readable = %v, want %v", name, req.OSCredentialStores.Readable, declared.Readable)
			}
		}
	})

	t.Run("absent declarations keep both gate and spawn empty", func(t *testing.T) {
		gateReq, spawnReq := runBoundary(t, nil, true)
		for name, req := range map[string]confine.Request{"gate": gateReq, "spawn": spawnReq} {
			if len(req.OSCredentialStores.Paths) != 0 || len(req.OSCredentialStores.Readable) != 0 {
				t.Fatalf("%s req leaked OS credential stores: %+v", name, req.OSCredentialStores)
			}
		}
	})

	// Effective-policy proof on supported hosts using controlled paths.
	t.Run("effective policy distinguishes declared grant from empty and unrelated declarations", func(t *testing.T) {
		testutil.RequireConfinement(t, confine.Available())
		admissiontest.Enable(t)

		home := fspath.CanonicalPath(t.TempDir())
		t.Setenv("HOME", home)
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf"))

		kmPaths, err := detectionpack.BundledKeyMaterialPaths()
		testutil.FailErr(t, "load bundled key-material floor", err)
		prev := confine.SetKeyMaterialPathsSource(func() []string { return kmPaths })
		t.Cleanup(func() { confine.SetKeyMaterialPathsSource(prev) })

		sshDir := filepath.Join(home, ".ssh")
		testutil.FailErr(t, "mkdir .ssh", os.MkdirAll(sshDir, 0o700))
		sshKey := filepath.Join(sshDir, "id_ed25519")
		testutil.FailErr(t, "write ssh key", os.WriteFile(sshKey, []byte("ssh-secret"), 0o600))

		var credFile string
		var unrelated confine.OSCredentialStores
		switch runtime.GOOS {
		case "linux":
			dir := filepath.Join(home, ".local", "share", "keyrings")
			testutil.FailErr(t, "mkdir keyrings", os.MkdirAll(dir, 0o700))
			credFile = filepath.Join(dir, "login.keyring")
			unrelated = confine.OSCredentialStores{Paths: []string{"~/Library/Keychains/"}, Readable: []string{"~/.unrelated-cred-store/"}}
		case "darwin":
			dir := filepath.Join(home, "Library", "Keychains")
			testutil.FailErr(t, "mkdir Keychains", os.MkdirAll(dir, 0o700))
			credFile = filepath.Join(dir, "login.keychain-db")
			unrelated = confine.OSCredentialStores{Paths: []string{"~/.local/share/keyrings/"}, Readable: []string{"~/.local/share/keyrings/"}}
		default:
			t.Skip("OS credential store verdict paths are Linux/Darwin-specific")
		}
		testutil.FailErr(t, "write cred file", os.WriteFile(credFile, []byte("cred-secret"), 0o600))

		_, declaredNoGrantReq := runBoundary(t, &declared, false)
		cNoGrant, ok := confine.DefaultConfinement(declaredNoGrantReq)
		if !ok || cNoGrant == nil {
			t.Skip("DefaultConfinement unavailable on this host")
		}
		// Once a supported host establishes confinement, subsequent setup failures must fail rather than skip.
		bNoGrant := confine.BoundaryOf(cNoGrant)
		if bNoGrant.Filesystem.Verdict(confine.AccessRead, credFile).Allowed {
			t.Fatalf("declared without grant allowed reading %s", credFile)
		}
		if bNoGrant.Filesystem.Verdict(confine.AccessRead, sshKey).Allowed {
			t.Fatalf("declared without grant allowed reading %s", sshKey)
		}

		_, declaredGrantedReq := runBoundary(t, &declared, true)
		cGranted, ok := confine.DefaultConfinement(declaredGrantedReq)
		if !ok || cGranted == nil {
			t.Fatal("DefaultConfinement failed for declared+granted after host established confinement")
		}
		bGranted := confine.BoundaryOf(cGranted)
		if !bGranted.Filesystem.Verdict(confine.AccessRead, credFile).Allowed {
			t.Fatalf("declared with grant denied reading %s", credFile)
		}
		if bGranted.Filesystem.Verdict(confine.AccessWrite, credFile).Allowed {
			t.Fatalf("declared with grant allowed writing %s", credFile)
		}
		if bGranted.Filesystem.Verdict(confine.AccessRead, sshKey).Allowed {
			t.Fatalf("declared with grant allowed reading %s", sshKey)
		}

		for name, stores := range map[string]*confine.OSCredentialStores{
			"empty":     nil,
			"unrelated": &unrelated,
		} {
			_, deniedReq := runBoundary(t, stores, true)
			cDenied, ok := confine.DefaultConfinement(deniedReq)
			if !ok || cDenied == nil {
				t.Fatalf("DefaultConfinement failed for %s+granted after host established confinement", name)
			}
			bDenied := confine.BoundaryOf(cDenied)
			if bDenied.Filesystem.Verdict(confine.AccessRead, credFile).Allowed {
				t.Fatalf("%s declaration with grant allowed reading %s (failed open)", name, credFile)
			}
			if bDenied.Filesystem.Verdict(confine.AccessRead, sshKey).Allowed {
				t.Fatalf("%s declaration with grant allowed reading %s", name, sshKey)
			}
		}
	})
}
