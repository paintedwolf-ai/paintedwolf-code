package toolexecution

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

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
