package confine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
)

func TestGrantedWriteRootsUnionedIntoWriteRoots(t *testing.T) {
	// A synthetic path outside temp/cache so the explicit grant is what puts it in-root.
	granted := "/opt/lycaon-test-durable-cache"

	roots, err := WriteRootsForBoundary(nil, nil, "")
	testutil.FailErr(t, "admit initial roots", err)
	if PathWithinRoots(granted, roots) {
		t.Fatal("grant must not be present before it is passed")
	}
	roots, err = WriteRootsForBoundary(nil, []string{granted}, "")
	testutil.FailErr(t, "admit write roots", err)
	if !PathWithinRoots(granted, roots) {
		t.Fatalf("granted write root %q not unioned into write roots: %v", granted, roots)
	}
}

// Standing roots distinguish protected stores from the host state tree.
func TestAttachedWriteRootRefused(t *testing.T) {
	withShippedCredentialStores(t)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	cases := []struct {
		name string
		root string
		code string // empty => allowed
	}{
		{"home", home, ""},
		{"fs-root", string(filepath.Separator), ""},
		{"relative", "relative/path", WriteRootCodeNotAbsolute},
		{"empty", "  ", WriteRootCodeNotAbsolute},
		{"ssh-secret", filepath.Join(home, ".ssh"), WriteRootCodeSecretStore},
		{"kube-secret", filepath.Join(home, ".kube"), WriteRootCodeSecretStore},
		{"gcloud-secret", filepath.Join(home, ".config", "gcloud"), WriteRootCodeSecretStore},
		{"azure-secret", filepath.Join(home, ".azure"), WriteRootCodeSecretStore},
		{"keychains-secret", filepath.Join(home, "Library", "Keychains"), WriteRootCodeSecretStore},
		{"keychains-parent", filepath.Join(home, "Library"), ""},
		{"docker-config-secret", filepath.Join(home, ".docker", "config.json"), WriteRootCodeSecretStore},
		{"docker-parent", filepath.Join(home, ".docker"), ""},
		{"docker-contexts-secret", filepath.Join(home, ".docker", "contexts"), WriteRootCodeSecretStore},
		// Runtime state beside denied files remains grantable.
		{"docker-buildx-state-ok", filepath.Join(home, ".docker", "buildx", "activity"), ""},
		{"under-home-ok", filepath.Join(home, "go", "pkg", "mod"), ""},
		{"opt-ok", "/opt/shared-cache", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refused, code := AttachedWriteRootRefused(tc.root)
			if tc.code == "" {
				if refused {
					t.Fatalf("AttachedWriteRootRefused(%q)=true code=%q want allowed", tc.root, code)
				}
				return
			}
			if !refused || code != tc.code {
				t.Fatalf("AttachedWriteRootRefused(%q)=(%v,%q) want (true,%q)", tc.root, refused, code, tc.code)
			}
		})
	}
}

// Protected descendants use the protected-grant lane.
func TestGrantedWriteRootRefused(t *testing.T) {
	withShippedCredentialStores(t)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	cases := []struct {
		name string
		root string
		code string // empty => allowed
	}{
		{"fs-root", string(filepath.Separator), ""},
		{"relative", "relative/path", WriteRootCodeNotAbsolute},
		{"empty", "  ", WriteRootCodeNotAbsolute},
		{"ssh-key-material", filepath.Join(home, ".ssh"), WriteRootCodeSecretStore},
		{"kube-secret", filepath.Join(home, ".kube"), WriteRootCodeSecretStore},
		{"keychains-key-material", filepath.Join(home, "Library", "Keychains"), WriteRootCodeSecretStore},
		{"docker-config-secret", filepath.Join(home, ".docker", "config.json"), WriteRootCodeSecretStore},
		{"docker-contexts-secret", filepath.Join(home, ".docker", "contexts"), WriteRootCodeSecretStore},
		{"docker-trust-key-material", filepath.Join(home, ".docker", "trust"), WriteRootCodeSecretStore},
		{"inside-store", filepath.Join(home, ".config", "gcloud", "logs"), WriteRootCodeSecretStore},
		// The ask adjudicated these; the floor protects what sits inside.
		{"docker-parent-ok", filepath.Join(home, ".docker"), ""},
		{"config-parent", filepath.Join(home, ".config"), ""},
		{"library-parent-ok", filepath.Join(home, "Library"), ""},
		{"home", home, ""},
		{"docker-buildx-state-ok", filepath.Join(home, ".docker", "buildx", "activity"), ""},
		{"under-home-ok", filepath.Join(home, "go", "pkg", "mod"), ""},
		{"opt-ok", "/opt/shared-cache", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refused, code := GrantedWriteRootRefused(tc.root, "")
			if tc.code == "" {
				if refused {
					t.Fatalf("GrantedWriteRootRefused(%q)=true code=%q want allowed", tc.root, code)
				}
				return
			}
			if !refused || code != tc.code {
				t.Fatalf("GrantedWriteRootRefused(%q)=(%v,%q) want (true,%q)", tc.root, refused, code, tc.code)
			}
		})
	}
}

func TestControlPlaneReadAndWriteLanesAreDistinct(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	project := t.TempDir()
	agents := filepath.Join(project, "AGENTS.md")
	overlay := filepath.Join(project, ".paintedwolf", "approvals.yaml")
	hostConfig := filepath.Join(configDir, "approvals.yaml")

	for _, path := range []string{agents, overlay} {
		if ControlPlaneReadDenied(path) {
			t.Errorf("project governance path %q must remain readable", path)
		}
		if ControlPlaneWriteDenied(path) {
			t.Errorf("project policy classified as host control plane: %q", path)
		}
		if _, ok := AgentPolicyPath(path, project); !ok {
			t.Errorf("project policy bypassed its review classification: %q", path)
		}
	}
	if !ControlPlaneReadDenied(hostConfig) || !ControlPlaneWriteDenied(hostConfig) {
		t.Fatalf("active host control plane must deny both lanes: %q", hostConfig)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve executable: %v", err)
	}
	if !ControlPlaneWriteDenied(exe) {
		t.Fatalf("active launcher must be write-denied: %q", exe)
	}
}

// A reviewed store-ancestor lease prepares as a plain root while the hard-deny
// floor keeps the catalogued store denied inside it.
func TestGrantedStoreAncestorPreparesWithFloorIntact(t *testing.T) {
	withShippedCredentialStores(t)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	dockerParent := filepath.Join(home, ".docker")

	prepared, err := prepareRequest(Request{
		Roots:             []string{t.TempDir()},
		GrantedWriteRoots: []string{dockerParent},
	})
	if err != nil {
		t.Fatalf("prepareRequest(granted %q): %v", dockerParent, err)
	}
	if len(prepared.GrantedWriteRoots) != 1 || prepared.GrantedWriteRoots[0] != dockerParent {
		t.Fatalf("granted roots = %v, want %q applied", prepared.GrantedWriteRoots, dockerParent)
	}

	specs, err := HardDenyWriteSpecs(Confinement{
		Roots:             prepared.Roots,
		GrantedWriteRoots: prepared.GrantedWriteRoots,
	})
	if err != nil {
		t.Fatalf("HardDenyWriteSpecs: %v", err)
	}
	store := fspath.CanonicalPath(filepath.Join(dockerParent, "config.json"))
	found := false
	for _, s := range specs {
		if s.Subpath == store {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("hard-deny specs %v do not cover %q — the granted ancestor must not open the store", specs, store)
	}
}

// Broker and boundary share the same path classifier.
func TestGrantedLaneAgreesWithSplitTaskOverlay(t *testing.T) {
	withShippedCredentialStores(t)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home dir")
	}
	t.Setenv(configdir.EnvConfigDir, filepath.Join(t.TempDir(), "state"))
	paths := []string{
		filepath.Join(home, ".docker"),
		filepath.Join(home, ".docker", "buildx", "activity"),
		filepath.Join(home, ".docker", "config.json"),
		filepath.Join(home, ".kube"),
		filepath.Join(home, ".config"),
		home,
		"/opt/shared-cache",
	}
	roots, protected := SplitChatOverlay(paths)
	for _, root := range roots {
		if refused, code := GrantedWriteRootRefused(root, ""); refused {
			t.Errorf("SplitChatOverlay routed %q as a plain root but GrantedWriteRootRefused refuses it (%s)", root, code)
		}
	}
	for _, grant := range protected {
		if refused, _ := GrantedWriteRootRefused(grant.ApprovedPath, ""); !refused {
			t.Errorf("SplitChatOverlay routed %q as protected but the plain-root lane would accept it", grant.ApprovedPath)
		}
	}
}

func withShippedCredentialStores(t *testing.T) {
	t.Helper()
	SetCredentialStorePathsSource(func() []string { return credentialStorePathFixture })
	t.Cleanup(func() { SetCredentialStorePathsSource(nil) })
}

// Attached ancestor roots inherit every denied descendant; granted ancestors
// do not — the ask reviewed them and the floor protects the descendants.
func TestAncestorsOfCredentialStoresSplitByLane(t *testing.T) {
	withShippedCredentialStores(t)
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		t.Skip("no home directory")
	}
	t.Setenv(configdir.EnvConfigDir, filepath.Join(t.TempDir(), "state"))

	ancestors := []string{
		filepath.Join(home, ".config"),
		filepath.Join(home, "Library"),
		home,
	}
	for _, p := range ancestors {
		if ok, code := AttachedWriteRootRefused(p); ok {
			t.Errorf("AttachedWriteRootRefused(%q) refused with %s; floors protect contained stores", p, code)
		}
		if ok, code := GrantedWriteRootRefused(p, ""); ok {
			t.Errorf("GrantedWriteRootRefused(%q) = true (%s), want allowed — the floor protects the stores inside", p, code)
		}
	}

	descendants := []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".aws", "cli"),
	}
	for _, p := range descendants {
		if ok, _ := AttachedWriteRootRefused(p); !ok {
			t.Errorf("AttachedWriteRootRefused(%q) = false, want refused", p)
		}
		if ok, _ := GrantedWriteRootRefused(p, ""); !ok {
			t.Errorf("GrantedWriteRootRefused(%q) = false, want refused — store descendants travel as protected grants", p)
		}
	}

	allowed := []string{
		filepath.Join(home, "Library", "Caches"),
		filepath.Join(home, "code", "myrepo"),
		filepath.Join(home, "cache", "objects"),
		"/opt/homebrew",
	}
	for _, p := range allowed {
		if ok, code := AttachedWriteRootRefused(p); ok {
			t.Errorf("AttachedWriteRootRefused(%q) = true (%s), want allowed", p, code)
		}
		if ok, code := GrantedWriteRootRefused(p, ""); ok {
			t.Errorf("GrantedWriteRootRefused(%q) = true (%s), want allowed", p, code)
		}
	}
}

func TestDraftWorkspaceGrantableOnBothLanes(t *testing.T) {
	// Workspace carve-outs remain attachable and grantable.
	cfg, err := configdir.UserConfigDir()
	if err != nil || strings.TrimSpace(cfg) == "" {
		t.Skip("no config dir")
	}
	draft := filepath.Join(cfg, "drafts", "parity-draft-id")
	if refused, code := AttachedWriteRootRefused(draft); refused {
		t.Fatalf("AttachedWriteRootRefused(draft scratch)=(%v,%q) want allowed", refused, code)
	}
	if refused, code := GrantedWriteRootRefused(draft, ""); refused {
		t.Fatalf("GrantedWriteRootRefused(draft scratch)=(%v,%q) want allowed", refused, code)
	}
	if refused, code := AttachedWriteRootRefused(cfg); !refused || code != WriteRootCodeSecretStore {
		t.Fatalf("AttachedWriteRootRefused(configdir)=(%v,%q) want refused secret store", refused, code)
	}
	if refused, code := GrantedWriteRootRefused(cfg, ""); !refused || code != WriteRootCodeControlPlane {
		t.Fatalf("GrantedWriteRootRefused(configdir)=(%v,%q) want refused control plane", refused, code)
	}
}

// A launch may be leased any folder of its own scratch, which its boundary opens
// anyway. Every other place in the state tree stays refused, however it is named.
func TestGrantedLaneFollowsTheSessionsOwnScratch(t *testing.T) {
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	own, other := enginepaths.SessionScratchUnder(state, "own"), enginepaths.SessionScratchUnder(state, "other")
	for _, dir := range []string{own, other} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(own, "link")
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	for root, allowed := range map[string]bool{
		own: true, filepath.Join(own, "repos"): true, filepath.Join(own, "repos", "made", "later"): true,
		other: false, filepath.Join(other, "repos"): false, link: false, filepath.Join(link, "repos"): false,
		filepath.Join(own, "..", "other"): false, filepath.Dir(own): false, own + "-beside": false, state: false,
		filepath.Join(state, "approvals.yaml"): false,
	} {
		want := ""
		if !allowed {
			want = WriteRootCodeControlPlane
		}
		if refused, code := GrantedWriteRootRefused(root, own); refused == allowed || code != want {
			t.Errorf("lease on %s = (%v,%q), want allowed %v", root, refused, code, allowed)
		}
		if refused, code := GrantedWriteRootRefused(root, ""); !refused || code != WriteRootCodeControlPlane {
			t.Errorf("lease on %s without a scratch = (%v,%q), want refused", root, refused, code)
		}
	}
}

// The approval gate and the path resolver read one verdict for the state tree.
// Reads follow the read-floor switch; writes never do.
func TestControlPlanePathDeniedIsOneVerdictForBothLanes(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	sessions := filepath.Join(configDir, "debug", "sessions")
	draft := filepath.Join(enginepaths.DraftsRootUnder(configDir), "p", "notes.md")
	ordinary := filepath.Join(t.TempDir(), "notes.md")

	if !ControlPlanePathDenied(sessions, false, "", "") || !ControlPlanePathDenied(sessions, true, "", "") {
		t.Fatalf("state tree path %q must be denied in both lanes", sessions)
	}
	if ControlPlanePathDenied(draft, false, "", "") || ControlPlanePathDenied(draft, true, "", "") {
		t.Fatalf("agent workspace %q is not the control plane", draft)
	}
	if ControlPlanePathDenied(ordinary, false, "", "") || ControlPlanePathDenied(ordinary, true, "", "") {
		t.Fatalf("ordinary path %q must not be control-plane denied", ordinary)
	}

	t.Run("read floor off keeps writes denied", func(t *testing.T) {
		t.Setenv("LYCAON_SANDBOX_DENY_READ", "off")
		if ControlPlanePathDenied(sessions, false, "", "") {
			t.Fatalf("the read-floor switch must remove the read verdict for %q", sessions)
		}
		if !ControlPlanePathDenied(sessions, true, "", "") || !ControlPlaneWriteDenied(sessions) {
			t.Fatalf("no switch removes the write verdict for %q", sessions)
		}
	})
}

// A session's own scratch is its workspace, as the floor treats it; every
// other session's scratch stays inside the control plane.
func TestControlPlanePathDeniedLeavesOnlyTheInvocationsScratch(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	own := enginepaths.SessionScratchUnder(configDir, "chat-own")
	worker := enginepaths.SessionScratchUnder(configDir, "worker-1")
	other := enginepaths.SessionScratchUnder(configDir, "chat-other")
	for _, dir := range []string{own, worker, other} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create scratch %q: %v", dir, err)
		}
	}

	for _, write := range []bool{false, true} {
		if ControlPlanePathDenied(filepath.Join(own, "flow.sh"), write, own, "") {
			t.Fatalf("own scratch denied (write=%v)", write)
		}
		if ControlPlanePathDenied(own, write, own, "") {
			t.Fatalf("own scratch root denied (write=%v)", write)
		}
		if !ControlPlanePathDenied(filepath.Join(other, "flow.sh"), write, own, "") {
			t.Fatalf("another session's scratch allowed (write=%v)", write)
		}
		if !ControlPlanePathDenied(filepath.Join(own, "flow.sh"), write, "", "") {
			t.Fatalf("scratch allowed without the invocation's scratch root (write=%v)", write)
		}
		// A worker's scratch is a sibling of its coordinator's; each reaches only its own.
		if !ControlPlanePathDenied(filepath.Join(own, "flow.sh"), write, worker, "") {
			t.Fatalf("worker reached its coordinator's scratch (write=%v)", write)
		}
		if !ControlPlanePathDenied(filepath.Join(worker, "flow.sh"), write, own, "") {
			t.Fatalf("coordinator reached its worker's scratch (write=%v)", write)
		}
		if ControlPlanePathDenied(filepath.Join(worker, "flow.sh"), write, worker, "") {
			t.Fatalf("worker scratch denied (write=%v)", write)
		}
	}
	if !ControlPlanePathDenied(filepath.Join(own+"-sibling", "flow.sh"), true, own, "") {
		t.Fatal("a sibling sharing the scratch root's prefix is not inside it")
	}
}

func TestWriteRootsForBoundarySymmetricAliases(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, "/opt/paintedwolf-fixture-state")
	roots, err := WriteRootsForBoundary(nil, []string{"/tmp"}, "")
	testutil.FailErr(t, "admit write roots", err)
	if runtime.GOOS == "darwin" {
		// Both /tmp and /private/tmp must be present.
		hasTmp := false
		hasPrivateTmp := false
		for _, r := range roots {
			if r == "/tmp" {
				hasTmp = true
			}
			if r == "/private/tmp" {
				hasPrivateTmp = true
			}
		}
		if !hasTmp || !hasPrivateTmp {
			t.Fatalf("WriteRootsForBoundary() missing symmetric tmp aliases: hasTmp=%v hasPrivateTmp=%v in %v", hasTmp, hasPrivateTmp, roots)
		}
	}
}

// A sibling that merely shares the /private/tmp spelling is not the temp tree.
func TestWriteRootsForBoundaryAliasesOnlyWholeSegments(t *testing.T) {
	for _, c := range []struct {
		path, root, rest string
		ok               bool
	}{
		{"/private/tmp", "/private/tmp", "", true},
		{"/private/tmp/x", "/private/tmp", "/x", true},
		{"/private/tmpX", "/private/tmp", "", false},
		{"/private/tmpX/y", "/private/tmp", "", false},
		{"/private/variant", "/private/var", "", false},
		{"/tmpfoo", "/tmp", "", false},
	} {
		rest, ok := pathUnder(c.path, c.root)
		if ok != c.ok || rest != c.rest {
			t.Errorf("pathUnder(%q, %q) = %q, %v; want %q, %v", c.path, c.root, rest, ok, c.rest, c.ok)
		}
	}
	if runtime.GOOS != "darwin" {
		return
	}
	roots, err := WriteRootsForBoundary([]string{"/private/tmpX/project", "/private/variant/project"}, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	for _, r := range roots {
		if strings.HasPrefix(r, "/tmpX") || strings.HasPrefix(r, "/variant") {
			t.Fatalf("WriteRootsForBoundary aliased a sibling of a /private root: %q in %v", r, roots)
		}
	}
}

// Under the user config directory only the toolchain catalog's residual
// state is a default write root, never the directories around it.
func TestStandardCacheDataRootsExcludeConfigHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "")
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("user config dir: %v", err)
	}
	residual := toolchain.ResidualRoots()
	roots := map[string]bool{}
	for _, r := range standardCacheDataRoots() {
		roots[r] = true
	}
	for _, want := range residual {
		if !roots[want] {
			t.Errorf("default roots miss residual toolchain state %s", want)
		}
	}
	for root := range roots {
		if PathAtOrUnder(root, configDir) && !slices.Contains(residual, root) {
			t.Errorf("default roots include %s under the config directory %s", root, configDir)
		}
	}
}

func TestWriteRootsForBoundaryIncludesSessionScratch(t *testing.T) {
	scratchDir := filepath.Join(t.TempDir(), "scratch", "sess-123")
	roots, err := WriteRootsForBoundary(nil, nil, scratchDir)
	testutil.FailErr(t, "admit write roots", err)
	if !PathWithinRoots(scratchDir, roots) {
		t.Fatalf("session scratch root %q not unioned into write roots: %v", scratchDir, roots)
	}
}

func TestDarwinTempAndCacheWithOverriddenTMPDIR(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Darwin confstr directories")
	}
	t.Setenv("TMPDIR", t.TempDir())
	roots, err := WriteRootsForBoundary(nil, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	if temp := platformUserTemp(); temp == "" || !slices.Contains(HostTemporaryLocations(), fspath.CanonicalPath(temp)) || PathWithinRoots(temp, roots) {
		t.Fatalf("shared temp %q in boundary %v", temp, roots)
	}
	if cache := platformUserCache(); cache == "" || !PathWithinRoots(cache, roots) {
		t.Fatalf("missing cache %q in boundary %v", cache, roots)
	}
}

func TestTemporaryWriteRefusalReportsRefusedPath(t *testing.T) {
	location := t.TempDir()
	t.Setenv("TMPDIR", location)
	root := fspath.CanonicalPath(location)
	rules, err := filesystemRules(Confinement{})
	testutil.FailErr(t, "compile default filesystem rules", err)
	path := root
	for depth := 1; depth <= 6; depth++ {
		path = filepath.Join(path, "build")
		verdict := rules.Verdict(AccessWrite, path)
		if verdict.Layer != FloorOutsideWriteRoots || verdict.Layer.Recovery().GrantPath(path) != path {
			t.Fatalf("depth %d: %+v", depth, verdict)
		}
	}
	rules, err = filesystemRules(Confinement{GrantedWriteRoots: []string{root}})
	testutil.FailErr(t, "compile filesystem rules with grant", err)
	if !rules.Verdict(AccessWrite, path).Allowed {
		t.Fatal("reviewed temp root did not admit nested write")
	}
}

func TestValidateAttachedWriteRootsAcceptsStateAncestorsWithoutMutation(t *testing.T) {
	safe := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(safe, "state"))
	roots := []string{safe, string(filepath.Separator)}
	if err := ValidateAttachedWriteRoots(roots); err != nil {
		t.Fatalf("state ancestor root was refused: %v", err)
	}
	if roots[0] != safe || roots[1] != string(filepath.Separator) {
		t.Fatalf("ValidateAttachedWriteRoots mutated roots: %v", roots)
	}
}

func TestValidateAttachedWriteRootsKeepsDirectStateEditorOnly(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "fixture-state")
	inside := filepath.Join(state, "private")
	testutil.FailErr(t, "create synthetic state", os.MkdirAll(inside, 0o700))
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "off")
	link := filepath.Join(t.TempDir(), "root")
	testutil.FailErr(t, "create state directory alias", os.Symlink(inside, link))

	for _, path := range []string{state, inside, link} {
		if err := ValidateAttachedWriteRoots([]string{path}); err == nil || err.Code != WriteRootCodeSecretStore {
			t.Fatalf("direct state root %q was admitted: %v", path, err)
		}
	}
}

func TestValidateAttachedWriteRootsAllowsSafeRoot(t *testing.T) {
	root := t.TempDir()
	if err := ValidateAttachedWriteRoots([]string{root}); err != nil {
		t.Fatalf("validate safe root %q: %v; read-deny=%v write-deny=%v", root, err, SecretReadDenyRoots(), KeyMaterialWritePaths())
	}
}

// Reviewed ancestors retain the exact-path floors for state and credentials.
func TestValidateGrantedWriteRootsLane(t *testing.T) {
	SetCredentialStorePathsSource(func() []string { return credentialStorePathFixture })
	t.Cleanup(func() { SetCredentialStorePathsSource(nil) })
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "resolve home", err)

	dockerParent := filepath.Join(home, ".docker")
	if err := ValidateGrantedWriteRoots([]string{dockerParent}, ""); err != nil {
		t.Fatalf("granted store ancestor refused: %v", err)
	}
	if err := ValidateAttachedWriteRoots([]string{dockerParent}); err != nil {
		t.Fatalf("attached store ancestor refused: %v", err)
	}
	state := filepath.Join(home, ".config", "fixture-state")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	if err := ValidateGrantedWriteRoots([]string{home}, ""); err != nil {
		t.Fatalf("reviewed state ancestor refused: %v", err)
	}
	if err := ValidateGrantedWriteRoots([]string{state}, ""); err == nil || err.Code != WriteRootCodeControlPlane {
		t.Fatalf("state directory should require an exact file: %v", err)
	}

	link := filepath.Join(t.TempDir(), "store")
	testutil.FailErr(t, "create symlink", os.Symlink(filepath.Join(home, ".kube"), link))
	if err := ValidateGrantedWriteRoots([]string{link}, ""); !errors.Is(err, ErrWriteRootRefused) {
		t.Fatalf("symlink alias of a store accepted on the granted lane: %v", err)
	}
}

func TestValidateEffectiveWriteRootsRefusesStateAncestors(t *testing.T) {
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "resolve home", err)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	for _, root := range []string{home, string(filepath.Separator)} {
		if err := validateEffectiveWriteRoots([]string{root}, nil); err == nil || err.Code != WriteRootCodeContainsState {
			t.Fatalf("state ancestor %s admitted: %v", root, err)
		}
	}
	if err := validateEffectiveWriteRoots([]string{"relative"}, nil); err == nil {
		t.Fatal("relative root accepted")
	}
}

func TestReadOnlyScratchIdentityAfterAliasResolution(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	own := enginepaths.SessionScratchUnder(state, "current")
	sibling := enginepaths.SessionScratchUnder(state, "other")
	testutil.FailErr(t, "create sibling", os.MkdirAll(sibling, 0700))
	testutil.FailErr(t, "link assigned folder", os.Symlink(sibling, own))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("session folder alias accepted")
	}
	testutil.FailErr(t, "remove folder alias", os.Remove(own))
	testutil.FailErr(t, "remove sibling", os.Remove(sibling))
	parent := filepath.Dir(own)
	testutil.FailErr(t, "remove scratch parent", os.Remove(parent))
	testutil.FailErr(t, "link scratch parent", os.Symlink(t.TempDir(), parent))
	if _, err := readOnlyScratchRoot(own); err == nil {
		t.Fatal("redirected scratch parent accepted")
	}
}

func TestLandingTargetDenied(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval home", err)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	state := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	draft := enginepaths.DraftWorkspaceUnder(state, "p1")
	for _, dir := range []string{
		filepath.Join(home, "work"),
		filepath.Join(state, "inside"),
		draft,
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".aws"),
		filepath.Join(home, ".config", "gh"),
	} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o700))
	}
	prevKeys := SetKeyMaterialSource(func() KeyMaterial { return KeyMaterial{Paths: []string{"~/.ssh/"}} })
	prevStores := SetCredentialStorePathsSource(func() []string { return []string{"~/.aws/credentials", "~/.config/gh/hosts.yml"} })
	t.Cleanup(func() {
		SetKeyMaterialSource(prevKeys)
		SetCredentialStorePathsSource(prevStores)
	})

	// Symlinks in an ordinary folder pointing at protected files are judged by the link's own entry path.
	linkToKey := filepath.Join(home, "work", "link-to-key")
	linkToCred := filepath.Join(home, "work", "link-to-cred")
	linkToState := filepath.Join(home, "work", "link-to-state")
	testutil.FailErr(t, "symlink key", os.Symlink(filepath.Join(home, ".ssh", "authorized_keys"), linkToKey))
	testutil.FailErr(t, "symlink cred", os.Symlink(filepath.Join(home, ".aws", "credentials"), linkToCred))
	testutil.FailErr(t, "symlink state", os.Symlink(filepath.Join(state, "inside", "x"), linkToState))

	plane := CurrentControlPlane()
	cases := []struct {
		name               string
		path               string
		allowAncestorMkdir bool
		want               LandingTargetDenial
	}{
		{name: "empty", path: "", want: LandingTargetAllowed},
		{name: "ordinary file", path: filepath.Join(home, "work", "ok.txt"), want: LandingTargetAllowed},
		{name: "draft workspace", path: filepath.Join(draft, "ok.txt"), want: LandingTargetAllowed},
		{name: "symlink to key material", path: linkToKey, want: LandingTargetAllowed},
		{name: "symlink to credential store", path: linkToCred, want: LandingTargetAllowed},
		{name: "symlink to host storage", path: linkToState, want: LandingTargetAllowed},
		{name: "control plane file", path: filepath.Join(state, "inside", "x"), want: LandingTargetHostStorage},
		{name: "control plane mkdir", path: filepath.Join(state, "newdir"), allowAncestorMkdir: true, want: LandingTargetHostStorage},
		{name: "state ancestor delete", path: filepath.Join(home, ".config"), allowAncestorMkdir: false, want: LandingTargetHostStorage},
		{name: "state ancestor mkdir", path: filepath.Join(home, ".config"), allowAncestorMkdir: true, want: LandingTargetAllowed},
		{name: "key material file", path: filepath.Join(home, ".ssh", "authorized_keys"), want: LandingTargetProtectedPath},
		{name: "key material mkdir", path: filepath.Join(home, ".ssh", "newdir"), allowAncestorMkdir: true, want: LandingTargetProtectedPath},
		{name: "credential store file", path: filepath.Join(home, ".aws", "credentials"), want: LandingTargetProtectedPath},
		{name: "credential rewrite sibling", path: filepath.Join(home, ".aws", ".tmp-credentials123"), want: LandingTargetProtectedPath},
		{name: "credential ancestor delete", path: filepath.Join(home, ".config", "gh"), allowAncestorMkdir: false, want: LandingTargetProtectedPath},
		{name: "credential ancestor mkdir", path: filepath.Join(home, ".config", "gh"), allowAncestorMkdir: true, want: LandingTargetAllowed},
	}
	for _, tc := range cases {
		if got := plane.ClassifyLandingTarget(tc.path, tc.allowAncestorMkdir); got != tc.want {
			t.Errorf("%s: ClassifyLandingTarget(%q, %v) = %q, want %q", tc.name, tc.path, tc.allowAncestorMkdir, got, tc.want)
		}
		if got := plane.LandingTargetDenied(tc.path, tc.allowAncestorMkdir); got != (tc.want != LandingTargetAllowed) {
			t.Errorf("%s: LandingTargetDenied(%q, %v) = %v, want %v", tc.name, tc.path, tc.allowAncestorMkdir, got, tc.want != LandingTargetAllowed)
		}
	}

	// Exact-path write approvals open key-material and credential-stores, never host storage.
	approved := plane.WithApprovedWritePaths([]string{
		filepath.Join(home, ".ssh", "authorized_keys"),
		filepath.Join(home, ".aws", "credentials"),
		filepath.Join(state, "inside", "x"),
	})
	if got := approved.ClassifyLandingTarget(filepath.Join(home, ".ssh", "authorized_keys"), false); got != LandingTargetAllowed {
		t.Errorf("approved key material = %q, want allowed", got)
	}
	if got := approved.ClassifyLandingTarget(filepath.Join(home, ".ssh", "id_rsa"), false); got != LandingTargetProtectedPath {
		t.Errorf("unapproved sibling key material = %q, want protected_path", got)
	}
	if got := approved.ClassifyLandingTarget(filepath.Join(home, ".aws", "credentials"), false); got != LandingTargetAllowed {
		t.Errorf("approved credential store = %q, want allowed", got)
	}
	if got := approved.ClassifyLandingTarget(filepath.Join(home, ".aws", ".tmp-credentials123"), false); got != LandingTargetAllowed {
		t.Errorf("approved credential rewrite sibling = %q, want allowed", got)
	}
	if got := approved.ClassifyLandingTarget(filepath.Join(state, "inside", "x"), false); got != LandingTargetHostStorage {
		t.Errorf("host storage with approval = %q, want host_storage", got)
	}
}
