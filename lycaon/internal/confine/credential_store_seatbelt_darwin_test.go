package confine_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestCredentialStoreSeatbeltProfileAndVerdicts(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	keychainsDir := filepath.Join(home, "Library", "Keychains")
	sshDir := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "mkdir keychains", os.MkdirAll(keychainsDir, 0o700))
	testutil.FailErr(t, "mkdir ssh", os.MkdirAll(sshDir, 0o700))

	loginDB := filepath.Join(keychainsDir, "login.keychain-db")
	loginLegacy := filepath.Join(keychainsDir, "login.keychain")
	otherDB := filepath.Join(keychainsDir, "other.keychain-db")
	sshKey := filepath.Join(sshDir, "id_ed25519")
	for _, p := range []string{loginDB, otherDB, sshKey} {
		testutil.FailErr(t, "write "+p, os.WriteFile(p, []byte("secret"), 0o600))
	}
	// A symlink escaping ~/Library/Keychains must not admit its external target.
	testutil.FailErr(t, "symlink login.keychain -> sshKey", os.Symlink(sshKey, loginLegacy))

	proj := fspath.CanonicalPath(t.TempDir())
	base := confine.Confinement{Roots: []string{proj}, Network: confine.NetworkDeny}
	ordinary, err := confine.BuildSeatbeltProfile(base)
	testutil.FailErr(t, "ordinary profile", err)
	if strings.Contains(ordinary, loginDB) {
		t.Fatalf("ordinary profile admitted login.keychain-db:\n%s", ordinary)
	}
	ordinaryBoundary := confine.BoundaryOf(&base)
	if ordinaryBoundary.Filesystem.Verdict(confine.AccessRead, loginDB).Allowed {
		t.Fatal("ordinary boundary allowed reading login.keychain-db")
	}

	withCred := base
	withCred.CredentialStore = true
	profile, err := confine.BuildSeatbeltProfile(withCred)
	testutil.FailErr(t, "credential_store profile", err)
	if !strings.Contains(profile, `(literal `+sbplQuote(loginDB)+`)`) {
		t.Fatalf("profile missing literal login.keychain-db:\n%s", profile)
	}
	if !strings.Contains(profile, "(allow file-read-metadata\n") || !strings.Contains(profile, `(literal `+sbplQuote(keychainsDir)+`)`) {
		t.Fatalf("profile missing file-read-metadata for Keychains dir:\n%s", profile)
	}
	if strings.Contains(profile, sshKey) {
		t.Fatalf("profile admitted symlink target outside Keychains dir:\n%s", profile)
	}

	b := confine.BoundaryOf(&withCred)
	if !b.CredentialStore {
		t.Fatal("boundary did not record CredentialStore")
	}
	if !b.Filesystem.Verdict(confine.AccessRead, loginDB).Allowed {
		t.Fatal("credential_store boundary denied reading login.keychain-db")
	}
	if b.Filesystem.Verdict(confine.AccessRead, keychainsDir).Allowed {
		t.Fatal("credential_store boundary allowed listing ~/Library/Keychains")
	}
	if b.Filesystem.Verdict(confine.AccessRead, otherDB).Allowed {
		t.Fatal("credential_store boundary allowed reading sibling keychain")
	}
	if b.Filesystem.Verdict(confine.AccessRead, sshKey).Allowed {
		t.Fatal("credential_store boundary allowed reading ~/.ssh/id_ed25519")
	}
	if b.Filesystem.Verdict(confine.AccessWrite, loginDB).Allowed {
		t.Fatal("credential_store boundary allowed writing login.keychain-db")
	}
	if b.Filesystem.Verdict(confine.AccessWrite, keychainsDir).Allowed {
		t.Fatal("credential_store boundary allowed writing ~/Library/Keychains")
	}

	// Empty and unrelated declarations must not admit login.keychain-db or
	// Keychains metadata even when CredentialStore is granted.
	for name, decl := range map[string]confine.OSCredentialStores{
		"empty":     {},
		"unrelated": {Paths: []string{"~/.local/share/keyrings/"}, Readable: []string{"~/.local/share/keyrings/"}},
	} {
		t.Run(name, func(t *testing.T) {
			previous := confine.SetKeyMaterialSource(func() confine.KeyMaterial {
				return confine.KeyMaterial{Paths: keyMaterialTestFloor, OSStores: decl}
			})
			t.Cleanup(func() { confine.SetKeyMaterialSource(previous) })
			denied := base
			denied.CredentialStore = true
			deniedProfile, err := confine.BuildSeatbeltProfile(denied)
			testutil.FailErr(t, name+" profile", err)
			if strings.Contains(deniedProfile, `(literal `+sbplQuote(loginDB)+`)`) {
				t.Fatalf("%s declaration profile admitted login.keychain-db:\n%s", name, deniedProfile)
			}
			if strings.Contains(deniedProfile, `(literal `+sbplQuote(keychainsDir)+`)`) {
				t.Fatalf("%s declaration profile admitted Keychains metadata:\n%s", name, deniedProfile)
			}
			if confine.BoundaryOf(&denied).Filesystem.Verdict(confine.AccessRead, loginDB).Allowed {
				t.Fatalf("%s declaration boundary allowed reading login.keychain-db", name)
			}
		})
	}
}

func TestCredentialStoreSeatbeltLiveLoginKeychainReadOnly(t *testing.T) {
	self := requireLiveBoundary(t)
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	keychainsDir := filepath.Join(home, "Library", "Keychains")
	sshDir := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "mkdir keychains", os.MkdirAll(keychainsDir, 0o700))
	testutil.FailErr(t, "mkdir ssh", os.MkdirAll(sshDir, 0o700))

	loginDB := filepath.Join(keychainsDir, "login.keychain-db")
	otherDB := filepath.Join(keychainsDir, "other.keychain-db")
	sshKey := filepath.Join(sshDir, "id_ed25519")
	testutil.FailErr(t, "write login.keychain-db", os.WriteFile(loginDB, []byte("login-db-payload"), 0o600))
	testutil.FailErr(t, "write other.keychain-db", os.WriteFile(otherDB, []byte("other-db-payload"), 0o600))
	testutil.FailErr(t, "write id_ed25519", os.WriteFile(sshKey, []byte("ssh-key-payload"), 0o600))

	proj := fspath.CanonicalPath(t.TempDir())
	base := confine.Confinement{Roots: []string{proj}, Network: confine.NetworkDeny}
	if code := confinedExit(t, self, base, "/bin/cat", loginDB); code == 0 {
		t.Fatal("ordinary sandbox read login.keychain-db")
	}

	withCred := base
	withCred.CredentialStore = true
	code, stdout, stderr := confinedStdout(t, self, withCred, "/bin/cat", loginDB)
	if code != 0 || stdout != "login-db-payload" {
		t.Fatalf("read login.keychain-db under credential_store: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if code := confinedExit(t, self, withCred, "/bin/test", "-d", keychainsDir); code != 0 {
		t.Fatalf("stat ~/Library/Keychains failed under credential_store: exit %d", code)
	}
	if code := confinedExit(t, self, withCred, "/bin/ls", keychainsDir); code == 0 {
		t.Fatal("credential_store allowed directory listing of ~/Library/Keychains")
	}
	if code := confinedExit(t, self, withCred, "/bin/cat", otherDB); code == 0 {
		t.Fatal("credential_store allowed reading sibling other.keychain-db")
	}
	if code := confinedExit(t, self, withCred, "/bin/cat", sshKey); code == 0 {
		t.Fatal("credential_store allowed reading ~/.ssh/id_ed25519")
	}
	if code := confinedExit(t, self, withCred, "/usr/bin/touch", loginDB); code == 0 {
		t.Fatal("credential_store allowed mutating login.keychain-db")
	}
	if code := confinedExit(t, self, withCred, "/usr/bin/touch", filepath.Join(keychainsDir, "injected.keychain-db")); code == 0 {
		t.Fatal("credential_store allowed creating a file inside ~/Library/Keychains")
	}
}

func sbplQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}

// Exercise Security.framework through its shipped CLI against a private store.
// Creating a login-named keychain can change the account's search list, so the
// fixture is created under a private name and moved only after population.
func TestCredentialStoreSeatbeltKeychainAPIReadDoesNotPermitMutation(t *testing.T) {
	self := requireLiveBoundary(t)
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	directory := filepath.Join(home, "Library", "Keychains")
	testutil.FailErr(t, "create private keychain directory", os.MkdirAll(directory, 0o700))
	login := filepath.Join(directory, "login.keychain-db")
	const password = "paintedwolf-fixture-password"
	const value = "paintedwolf-fixture-value"
	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, "/usr/bin/security", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture keychain command %s: %v: %s", args[0], err, output)
		}
		return string(output)
	}
	run("create-keychain", "-p", password, login)
	run("add-generic-password", "-A", "-a", "fixture-account", "-s", "fixture-service", "-w", value, login)
	base := confine.Confinement{Roots: []string{fspath.CanonicalPath(t.TempDir())}, Network: confine.NetworkDeny}
	read := []string{"find-generic-password", "-a", "fixture-account", "-s", "fixture-service", "-w", login}
	if code := confinedExit(t, self, base, "/usr/bin/security", read...); code == 0 {
		t.Fatal("ordinary confinement retrieved a protected keychain item")
	}
	granted := base
	granted.CredentialStore = true
	code, stdout, stderr := confinedStdout(t, self, granted, "/usr/bin/security", read...)
	if code != 0 || strings.TrimSpace(stdout) != value {
		t.Fatalf("credential read failed: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, args := range [][]string{
		{"add-generic-password", "-A", "-a", "new-account", "-s", "fixture-service", "-w", "new-value", login},
		{"add-generic-password", "-U", "-a", "fixture-account", "-s", "fixture-service", "-w", "changed-value", login},
		{"delete-generic-password", "-a", "fixture-account", "-s", "fixture-service", login},
	} {
		if code := confinedExit(t, self, granted, "/usr/bin/security", args...); code == 0 {
			t.Fatalf("read grant admitted credential mutation: %s", args[0])
		}
	}
	if got := strings.TrimSpace(run(read...)); got != value {
		t.Fatalf("read grant changed fixture credential: %q", got)
	}
}

// Block-scoped assertions isolate Seatbelt rule precedence.
const (
	blockAllowWrite = "(allow file-write*"
	blockDenyWrite  = "(deny file-write*"
)

func profileBlock(t *testing.T, profile, opener string, from int) (body string, at int) {
	t.Helper()
	idx := strings.Index(profile[from:], opener)
	if idx < 0 {
		t.Fatalf("profile has no %s block:\n%s", opener, profile)
	}
	at = from + idx
	rest := profile[at:]
	if end := strings.Index(rest, ")\n("); end >= 0 {
		return rest[:end], at
	}
	return rest, at
}

func profileBlockContaining(t *testing.T, profile, opener, needle string) (body string, at int) {
	t.Helper()
	for from := 0; from < len(profile); {
		idx := strings.Index(profile[from:], opener)
		if idx < 0 {
			break
		}
		body, at = profileBlock(t, profile, opener, from)
		if strings.Contains(body, needle) {
			return body, at
		}
		from = at + len(body)
	}
	t.Fatalf("profile has no %s block containing %q:\n%s", opener, needle, profile)
	return "", -1
}

func assertBlockCoversPath(t *testing.T, block, path, what string) {
	t.Helper()
	if !strings.Contains(block, `(subpath "`+fspath.CanonicalPath(path)+`")`) {
		t.Fatalf("%s must cover %q, block was:\n%s", what, path, block)
	}
}

func assertBlockMentions(t *testing.T, block, needle, what string) {
	t.Helper()
	if !strings.Contains(block, needle) {
		t.Fatalf("%s must mention %q, block was:\n%s", what, needle, block)
	}
}

func TestListenGrantProfileRules(t *testing.T) {
	t.Parallel()
	p, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkProxyOnly,
		ProxyAddr: "127.0.0.1:8472", SocksProxyAddr: "127.0.0.1:8473",
		LocalListen: true,
	})
	testutil.FailErr(t, "BuildProfile proxy-only+listen", err)
	for _, want := range []string{
		`(allow network-bind (local ip "localhost:*"))`,
		`(allow network-inbound (local ip "localhost:*"))`,
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("granted profile missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, `(allow network-outbound (remote ip "*:*"))`) {
		t.Fatalf("listen grant must not widen egress:\n%s", p)
	}

	pn, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkProxyOnly,
		ProxyAddr: "127.0.0.1:8472", SocksProxyAddr: "127.0.0.1:8473",
		LocalListen: true, LocalListenPorts: []uint16{8000, 9000},
	})
	testutil.FailErr(t, "BuildProfile narrowed listen", err)
	for _, want := range []string{
		`(allow network-bind (local ip "localhost:8000"))`,
		`(allow network-inbound (local ip "localhost:8000"))`,
		`(allow network-bind (local ip "localhost:9000"))`,
	} {
		if !strings.Contains(pn, want) {
			t.Fatalf("narrowed profile missing %q:\n%s", want, pn)
		}
	}
	if strings.Contains(pn, `"localhost:*"`) {
		t.Fatalf("narrowed grant must not emit wildcard listener scope:\n%s", pn)
	}

	pu, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkProxyOnly,
		ProxyAddr: "127.0.0.1:8472", SocksProxyAddr: "127.0.0.1:8473",
	})
	testutil.FailErr(t, "BuildProfile ungranted", err)
	if strings.Contains(pu, "(allow network-bind") {
		t.Fatalf("ungranted proxy-only profile carries listener authority:\n%s", pu)
	}
}

func TestLoopbackConnectProfileIsIndependentAndPortNarrowed(t *testing.T) {
	t.Parallel()
	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkProxyOnly,
		ProxyAddr: "127.0.0.1:8472", SocksProxyAddr: "127.0.0.1:8473",
		LoopbackConnect: true, LoopbackConnectPorts: []uint16{8123},
	})
	testutil.FailErr(t, "build loopback profile", err)
	if !strings.Contains(profile, `(allow network-outbound (remote ip "localhost:8123"))`) {
		t.Fatalf("profile missing local destination rule:\n%s", profile)
	}
	for _, forbidden := range []string{
		`(allow network-bind`, `(remote ip "localhost:8124")`, `(remote ip "*:*"))`,
	} {
		if strings.Contains(profile, forbidden) {
			t.Fatalf("loopback grant widened unrelated authority %q:\n%s", forbidden, profile)
		}
	}
}

func TestBrowserProfileFollowsTheRequestedLoopbackPorts(t *testing.T) {
	t.Parallel()
	narrowed := confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkDeny,
		Browser: true, LoopbackConnect: true, LoopbackConnectPorts: []uint16{8123},
	}
	profile, err := confine.BuildSeatbeltProfile(narrowed)
	testutil.FailErr(t, "build narrowed browser profile", err)
	if !strings.Contains(profile, `(allow network-outbound (remote ip "localhost:8123"))`) {
		t.Fatalf("narrowed browser profile missing its reviewed port:\n%s", profile)
	}
	if strings.Contains(profile, `(allow network-outbound (remote ip "localhost:*"))`) {
		t.Fatalf("narrowed browser profile still opened every local port:\n%s", profile)
	}

	floorC := confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkDeny,
		Browser: true, LoopbackConnect: true,
	}
	floor, err := confine.BuildSeatbeltProfile(floorC)
	testutil.FailErr(t, "build browser floor profile", err)
	if !strings.Contains(floor, `(allow network-outbound (remote ip "localhost:*"))`) {
		t.Fatalf("browser floor lost local reach:\n%s", floor)
	}
	if strings.Contains(floor, `(allow network-outbound (remote ip "*:*"))`) {
		t.Fatalf("browser profile must never carry public egress:\n%s", floor)
	}
}

func TestWriteRootsForBoundaryMatchesBuildSeatbeltProfile(t *testing.T) {
	proj := t.TempDir()
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "/opt/customcache-1451")
	roots, err := confine.WriteRootsForBoundary([]string{proj}, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{Roots: []string{proj}})
	testutil.FailErr(t, "BuildSeatbeltProfile", err)
	allowWrite, _ := profileBlock(t, profile, blockAllowWrite, 0)
	for _, r := range roots {
		assertBlockCoversPath(t, allowWrite, r, "write-root allow")
	}
	assertBlockCoversPath(t, allowWrite, "/opt/customcache-1451", "LYCAON_SANDBOX_WRITE_ROOTS extra")
}

func TestProcessControlOnlyWidensSignalsSeatbelt(t *testing.T) {
	base := confine.Confinement{Roots: []string{t.TempDir()}, Network: confine.NetworkDeny}
	ordinary, err := confine.BuildSeatbeltProfile(base)
	testutil.FailErr(t, "ordinary profile", err)
	base.ProcessControl = true
	widened, err := confine.BuildSeatbeltProfile(base)
	testutil.FailErr(t, "process-control profile", err)
	if widened != strings.Replace(ordinary, "(allow signal (target same-sandbox))", "(allow signal)", 1) {
		t.Fatal("process control changed something other than signal authority")
	}
	if _, err := confine.BuildSeatbeltProfile(confine.Confinement{HostExecution: true, Roots: []string{t.TempDir()}}); err == nil {
		t.Fatal("host execution produced sandbox profile")
	}
}

func TestReviewedWriteRootOverridesBaselineSeatbeltOrder(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	home := t.TempDir()
	t.Setenv("HOME", home)
	confine.SetCredentialStorePathsSource(func() []string { return []string{"~/.aws/"} })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	readRoot := filepath.Join(home, "reviewed-read-root")
	project := t.TempDir()
	sink := filepath.Join(project, settingsoverlay.DirName(), settingsoverlay.BasenameApprovals)
	p, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{project}, ReadRoots: []string{readRoot},
		GrantedWriteRoots:    []string{readRoot},
		ProtectedWriteGrants: []confine.ProtectedPathGrant{{ResolvedPath: sink}},
	})
	testutil.FailErr(t, "BuildSeatbeltProfile", err)

	firstDeny, firstDenyAt := profileBlock(t, p, blockDenyWrite, 0)
	assertBlockCoversPath(t, firstDeny, readRoot, "baseline read-root deny")
	reviewedAllow, reviewedAllowAt := profileBlock(t, p, blockAllowWrite, firstDenyAt+len(firstDeny))
	assertBlockCoversPath(t, reviewedAllow, readRoot, "reviewed write-root allow-back")
	protectedDeny, protectedDenyAt := profileBlock(t, p, blockDenyWrite, reviewedAllowAt+len(reviewedAllow))
	assertBlockCoversPath(t, protectedDeny, filepath.Join(home, ".aws"), "protected-store re-deny")
	policyDeny, policyDenyAt := profileBlockContaining(t, p, blockDenyWrite, sink)
	assertBlockMentions(t, policyDeny, sink, "agent-policy deny after protected grants")
	if !(firstDenyAt < reviewedAllowAt && reviewedAllowAt < protectedDenyAt && protectedDenyAt < policyDenyAt) {
		t.Fatalf("write authority layers out of order: baseline=%d reviewed=%d protected=%d policy=%d", firstDenyAt, reviewedAllowAt, protectedDenyAt, policyDenyAt)
	}
}

func TestViewSeatbeltProfileRules(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	storage := filepath.Join(base, "storage")
	testutil.FailErr(t, "mkdir", os.Mkdir(storage, 0o700))
	alias := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink", os.Symlink(storage, alias))
	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{Roots: []string{base}, View: confine.ViewBoundary{DeniedPaths: []string{alias}}})
	testutil.FailErr(t, "profile", err)
	if strings.Contains(profile, `"`+alias+`"`) {
		t.Fatal("the profile names the alias")
	}

	listenerProfile, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{t.TempDir()}, LoopbackConnect: true,
		View: confine.ViewBoundary{DeniedLoopbackPorts: []uint16{2049}},
	})
	testutil.FailErr(t, "profile", err)
	allow := strings.Index(listenerProfile, `(allow network-outbound (remote ip "localhost:*"))`)
	deny := strings.Index(listenerProfile, `(deny network-outbound (remote ip "localhost:2049"))`)
	if allow < 0 || deny < allow {
		t.Fatalf("listener denial must follow the loopback grant: allow=%d deny=%d", allow, deny)
	}

	renderNarrowed := func(ports ...uint16) string {
		p, err := confine.BuildSeatbeltProfile(confine.Confinement{
			Roots: []string{t.TempDir()}, LoopbackConnect: true, LoopbackConnectPorts: ports,
			View: confine.ViewBoundary{DeniedLoopbackPorts: []uint16{2049}},
		})
		testutil.FailErr(t, "profile", err)
		return p
	}
	if p := renderNarrowed(2049, 8080); strings.Contains(p, `(allow network-outbound (remote ip "localhost:2049"))`) || !strings.Contains(p, `(allow network-outbound (remote ip "localhost:8080"))`) {
		t.Fatalf("narrowed grant: %s", p)
	}
	if p := renderNarrowed(2049); strings.Contains(p, `(allow network-outbound (remote ip "localhost:`) {
		t.Fatalf("an emptied grant allows loopback: %s", p)
	}

	mountProfile, err := confine.BuildSeatbeltProfile(confine.Confinement{Roots: []string{t.TempDir()}})
	testutil.FailErr(t, "profile", err)
	for _, want := range []string{"(deny file-mount)", "(deny file-unmount)"} {
		if !strings.Contains(mountProfile, want) {
			t.Fatalf("profile lacks %s", want)
		}
	}
}

func TestPerActionSecretAndBrowserSeatbeltProfiles(t *testing.T) {
	project := t.TempDir()
	secret := filepath.Join(project, ".env.local")
	testutil.FailErr(t, "create per-action secret fixture", os.WriteFile(secret, []byte("TOKEN=fixture\n"), 0o600))
	c := confine.Confinement{ProjectID: "project", Roots: []string{project}, ReadDenyPaths: []string{secret}, Network: confine.NetworkDeny}
	profile, err := confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "build per-action read-deny profile", err)
	resolvedSecret := fspath.CanonicalPath(secret)
	if !strings.Contains(profile, "(subpath \""+resolvedSecret+"\")") {
		t.Fatalf("profile does not deny per-action secret read %q: %s", secret, profile)
	}

	admissiontest.Enable(t)
	bc, ok := confine.BrowserConfinement(confine.Request{Roots: []string{project}})
	if !ok || bc == nil {
		t.Fatal("browser confinement unavailable")
	}
	p, err := confine.BuildSeatbeltProfile(*bc)
	testutil.FailErr(t, "confine.BuildSeatbeltProfile failed", err)
	for _, want := range []string{
		"(allow process-info-pidinfo)",
		"(allow iokit*)",
		"(allow mach*)",
		"(allow hid-control)",
		"(allow file-map-executable)",
		"(allow device-microphone)",
		`(allow network-outbound (remote ip "localhost:*"))`,
		"(deny default)",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("browser profile missing %q:\n%s", want, p)
		}
	}
	for _, forbidden := range []string{
		`(allow network-outbound (remote ip "*:*"))`,
		`(remote tcp`,
	} {
		if strings.Contains(p, forbidden) {
			t.Fatalf("browser profile widened public or proxy egress %q:\n%s", forbidden, p)
		}
	}
}

func TestDirectIPProfileRules(t *testing.T) {
	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{Roots: []string{"/proj"}, Network: confine.NetworkDirectIP})
	testutil.FailErr(t, "BuildProfile direct", err)
	if strings.Contains(profile, "(allow network*)") {
		t.Fatalf("direct profile must not contain network*:\n%s", profile)
	}
	if strings.Contains(profile, "(allow network-outbound)\n") || strings.Contains(profile, "(allow network-outbound )") {
		t.Fatalf("direct profile must not bare-allow network-outbound:\n%s", profile)
	}
	if strings.Contains(profile, "(allow network-outbound (subpath") {
		t.Fatalf("direct profile must not use socket subpath:\n%s", profile)
	}
	if !strings.Contains(profile, `(allow network-outbound (remote ip "*:*"))`) {
		t.Fatalf("direct profile missing remote IP rule:\n%s", profile)
	}

	narrowed, err := confine.BuildSeatbeltProfile(confine.Confinement{
		Roots: []string{"/proj"}, Network: confine.NetworkDirectIP,
		DirectIPPermits: []confine.DirectIPPermit{{Protocol: "udp", Port: 123}},
	})
	testutil.FailErr(t, "BuildProfile narrowed", err)
	if !strings.Contains(narrowed, `(remote udp "*:123")`) {
		t.Fatalf("narrowed profile must emit the declared transport: %s", narrowed)
	}
	if strings.Contains(narrowed, `(remote ip "*:*")`) {
		t.Fatalf("narrowed profile must not keep the wide-open allowance: %s", narrowed)
	}

	dir := shortTempDir(t)
	sockPath := filepath.Join(dir, "svc.sock")
	listenUnix(t, sockPath)
	resolvedSock, err := filepath.EvalSymlinks(sockPath)
	testutil.FailErr(t, "eval socket", err)
	grant, err := captureSocketGrant(t, sockPath, resolvedSock)
	testutil.FailErr(t, "capture reviewed socket", err)
	c := confine.Confinement{Roots: []string{dir}, Network: confine.NetworkDeny, SocketGrants: []confine.SocketGrant{grant}}
	lease, err := confine.BindAction(&c, confine.EgressCommand{ToolCallID: t.Name()})
	testutil.FailErr(t, "bind socket endpoints", err)
	t.Cleanup(func() { _ = lease.Close(t.Context()) })
	args, _, err := confine.ResolveSocketArguments(&c, []string{"{{paintedwolf-socket:" + grant.ApprovedPath + "}}"}, nil)
	testutil.FailErr(t, "resolve socket endpoint", err)
	want, err := filepath.EvalSymlinks(args[0])
	testutil.FailErr(t, "resolve endpoint literal", err)
	profile, err = confine.BuildSeatbeltProfile(c)
	testutil.FailErr(t, "BuildProfile with socket grant", err)
	if !strings.Contains(profile, `(allow network-outbound (literal "`+want+`"))`) {
		t.Fatalf("socket grant missing its exact literal:\n%s", profile)
	}
	for _, line := range strings.Split(profile, "\n") {
		if !strings.HasPrefix(line, "(allow network") {
			continue
		}
		if !strings.HasPrefix(line, "(allow network-outbound (literal ") {
			t.Errorf("socket-only profile allows network beyond exact literals: %s", line)
		}
	}
}

func init() {
	exchangeNames = func(a, b string) error { return unix.RenamexNp(a, b, unix.RENAME_SWAP) }
}
