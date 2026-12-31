package launchverify

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pkgmanifest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStorePolicyRequiresAnExplicitImmutableClosure(t *testing.T) {
	const store = "/selected/store"
	const output = store + "/generation"
	const image = output + "/lib/code.so"
	policy, err := NewStorePolicy(store, []string{output})
	testutil.FailErr(t, "select closure", err)
	facts := map[string]fileFacts{
		"/": {mode: fs.ModeDir | 0o755}, "/selected": {mode: fs.ModeDir | 0o755},
		store:  {mode: fs.ModeDir | fs.ModeSticky | 0o775},
		output: {mode: fs.ModeDir | 0o555}, output + "/lib": {mode: fs.ModeDir | 0o555},
		image: {inode: 17, mode: 0o555},
	}
	stat := func(path string) (fileFacts, error) {
		value, ok := facts[path]
		if !ok {
			return fileFacts{}, os.ErrNotExist
		}
		return value, nil
	}
	testutil.FailErr(t, "verify selected library", policy.verifyMapping(stat, mapping{inode: 17, path: image}))
	// Each refused path is as clean as the selected library, so only the
	// closure can refuse it.
	for _, dir := range []string{store + "/unselected", output + "-other", "/usr", "/usr/lib"} {
		facts[dir] = fileFacts{mode: fs.ModeDir | 0o555}
	}
	for _, path := range []string{store + "/unselected/lib.so", "/usr/lib/libc.so", output + "-other/lib.so", output + "/../generation/lib.so"} {
		facts[path] = facts[image]
	}
	for _, path := range []string{store, store + "/unselected/lib.so", "/usr/lib/libc.so", output + "-other/lib.so", output + "/../generation/lib.so"} {
		err := policy.verifyMapping(stat, mapping{inode: 17, path: path})
		if err == nil || !strings.Contains(err.Error(), "outside the administrator-selected closure") {
			t.Fatalf("mapping %s: %v, want refusal as outside the closure", path, err)
		}
	}
	widened, err := NewStorePolicy(store, []string{output, output + "-other", store + "/unselected"})
	testutil.FailErr(t, "select further outputs", err)
	for _, path := range []string{store + "/unselected/lib.so", output + "-other/lib.so"} {
		testutil.FailErr(t, "verify "+path+" once selected", widened.verifyMapping(stat, mapping{inode: 17, path: path}))
	}
	for _, changed := range []struct {
		path  string
		facts fileFacts
	}{
		{image, fileFacts{inode: 17, mode: 0o755}},
		{image, fileFacts{inode: 18, mode: 0o555}},
		{image, fileFacts{device: 1, inode: 17, mode: 0o555}},
		{image, fileFacts{inode: 17, uid: 1000, mode: 0o555}},
		{image, fileFacts{inode: 17, mode: fs.ModeSymlink | 0o555}},
		{output, fileFacts{mode: fs.ModeDir | 0o755}},
		{store, fileFacts{mode: fs.ModeDir | 0o775}},
		{store, fileFacts{mode: fs.ModeDir | fs.ModeSticky | 0o777}},
		{store, fileFacts{uid: 1000, mode: fs.ModeDir | fs.ModeSticky | 0o775}},
		{"/selected", fileFacts{mode: fs.ModeDir | 0o775}},
	} {
		original := facts[changed.path]
		facts[changed.path] = changed.facts
		if policy.verifyMapping(stat, mapping{inode: 17, path: image}) == nil {
			t.Fatalf("accepted modified %s: %+v", changed.path, changed.facts)
		}
		facts[changed.path] = original
	}
	for _, bad := range []struct {
		store   string
		outputs []string
	}{
		{"/", []string{output}}, {"relative", []string{output}}, {store, nil},
		{store, []string{output, output}}, {store, []string{output + "/nested"}},
		{store, []string{"/another/output"}},
	} {
		if _, err := NewStorePolicy(bad.store, bad.outputs); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestSelectedGenerationBindsTheRunningInodeAndManifestRoot(t *testing.T) {
	proc, verifier := newFixture(t)
	proc.add(fakeProcess{pid: 301, ppid: 300, uid: 1000, euid: 1000, image: engineImage})
	output := filepath.Join(t.TempDir(), "generation")
	root := filepath.Join(output, "lib", "painted-wolf-code")
	image := filepath.Join(root, "bin", "pw")
	testutil.FailErr(t, "create private bin", os.MkdirAll(filepath.Dir(image), 0o755))
	actualImage, err := os.Readlink(filepath.Join(proc.root, "301", "exe"))
	testutil.FailErr(t, "resolve actual image", err)
	testutil.FailErr(t, "link actual image", os.Link(actualImage, image))
	policy, err := NewStorePolicy(filepath.Dir(output), []string{output})
	testutil.FailErr(t, "select generation", err)
	verifier.StorePolicy, verifier.InstallRoot = policy, root
	verifier.Manifest = &pkgmanifest.Manifest{InstallRoot: root, Executables: []pkgmanifest.Executable{entryOf(image, engineImage)}}
	testutil.FailErr(t, "verify actual inode", verifier.VerifyExecutable(301, RoleEngine))
	testutil.FailErr(t, "unlink installed image", os.Remove(image))
	testutil.FailErr(t, "copy identical image", os.WriteFile(image, engineImage, 0o555))
	if err := verifier.VerifyExecutable(301, RoleEngine); CodeOf(err) != CodeExecutableMismatch {
		t.Fatalf("copied inode: %v", err)
	}
	verifier.Manifest.InstallRoot += "-other"
	if err := verifier.VerifyExecutable(301, RoleEngine); CodeOf(err) != CodeManifestUnreadable {
		t.Fatalf("wrong root: %v", err)
	}
	verifier.Manifest.InstallRoot, verifier.InstallRoot = root+"/..", root+"/.."
	if err := verifier.VerifyExecutable(301, RoleEngine); CodeOf(err) != CodeManifestUnreadable {
		t.Fatalf("unclean selected root: %v", err)
	}
	verifier.InstallRoot = ""
	if err := verifier.VerifyExecutable(301, RoleEngine); CodeOf(err) != CodeManifestUnreadable {
		t.Fatalf("unspecified root: %v", err)
	}
}

func TestSelectedClosureChainKeepsNamespaceAndPeerChecks(t *testing.T) {
	proc, verifier := newFixture(t)
	proc.add(fakeProcess{pid: 300, ppid: 1, uid: 1000, euid: 1000, start: 10, image: desktopImage})
	proc.add(fakeProcess{pid: 301, ppid: 300, uid: 1000, euid: 1000, start: 20, image: engineImage})
	output := filepath.Join(t.TempDir(), "generation")
	root := filepath.Join(output, "lib", "painted-wolf-code")
	testutil.FailErr(t, "create selected root", os.MkdirAll(filepath.Join(root, "bin"), 0o755))
	verifier.Manifest = &pkgmanifest.Manifest{InstallRoot: root}
	for _, role := range []struct {
		pid   int
		name  string
		image []byte
	}{
		{300, "painted-wolf-code", desktopImage}, {301, "pw", engineImage},
	} {
		path := filepath.Join(root, "bin", role.name)
		target, err := os.Readlink(filepath.Join(proc.root, strconv.Itoa(role.pid), "exe"))
		testutil.FailErr(t, "resolve running image", err)
		testutil.FailErr(t, "link selected image", os.Link(target, path))
		verifier.Manifest.Executables = append(verifier.Manifest.Executables, entryOf(path, role.image))
		testutil.FailErr(t, "write selected maps", os.WriteFile(filepath.Join(proc.root, strconv.Itoa(role.pid), "maps"), []byte(fmt.Sprintf("00400000-00500000 r-xp 00000000 fd:01 %d %s\n", role.pid, path)), 0o644))
		proc.files[path] = fileFacts{device: 0xfd01, inode: uint64(role.pid), mode: 0o555}
		for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
			proc.files[dir] = fileFacts{mode: fs.ModeDir | 0o555}
			if dir == "/" {
				break
			}
		}
	}
	policy, err := NewStorePolicy(filepath.Dir(output), []string{output})
	testutil.FailErr(t, "select closure", err)
	verifier.StorePolicy, verifier.InstallRoot = policy, root
	// Explicit selected closures do not consult the native generation policy.
	testutil.FailErr(t, "withdraw native policy", os.Remove(proc.policyPath))
	chain, err := verifier.VerifyChain(301, 1000)
	testutil.FailErr(t, "verify selected closure chain", err)
	if chain.Generation != "" || chain.Manifest != verifier.Manifest {
		t.Fatalf("selected chain = %+v", chain)
	}
	testutil.FailErr(t, "recheck selected chain", verifier.Recheck(chain))
	status := filepath.Join(proc.root, "301", "status")
	raw, err := os.ReadFile(status)
	testutil.FailErr(t, "read peer status", err)
	testutil.FailErr(t, "attach peer tracer", os.WriteFile(status, bytes.Replace(raw, []byte("TracerPid:\t0"), []byte("TracerPid:\t7"), 1), 0o644))
	if err := verifier.Recheck(chain); CodeOf(err) != CodeProcessTraced {
		t.Fatalf("traced selected peer: %v", err)
	}
	testutil.FailErr(t, "clear tracer", os.WriteFile(status, raw, 0o644))
	verifier.NamespaceReader = func(string, int) (NamespaceFacts, error) { return NamespaceFacts{}, nil }
	if _, err := verifier.VerifyChain(301, 1000); err == nil {
		t.Fatal("selected closure bypassed protected namespace")
	}
}
