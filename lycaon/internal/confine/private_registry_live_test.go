package confine_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

const registryToken = "made-up-registry-token"

// A person's private registry stays the one a package comes from while the file
// that names it is closed to the package. Both registries here offer the same
// name, as they do when somebody publishes a private name elsewhere.
func TestPackageComesFromTheConfiguredRegistryWhileItsTokenIsClosed(t *testing.T) {
	helper := requireLiveBoundary(t)
	npx, err := exec.LookPath("npx")
	if err != nil {
		t.Skip("npx is not installed")
	}
	private, public := packageRegistry(t, "private", registryToken), packageRegistry(t, "public", "")
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%v", closed), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			workspace := filepath.Join(home, "project")
			testutil.FailErr(t, "create project", os.MkdirAll(workspace, 0o700))
			write := func(path, text string) string {
				testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o600))
				return path
			}
			write(filepath.Join(workspace, "package.json"), `{"name":"project","version":"1.0.0"}`)
			host := strings.TrimPrefix(private.URL, "http:")
			write(filepath.Join(home, ".npmrc"), fmt.Sprintf("registry=%s/\n%s/:_authToken=%s\n", private.URL, host, registryToken))
			// Stands for the public registry npm falls back to.
			t.Setenv("npm_config_globalconfig", write(filepath.Join(home, "global-settings"), "registry="+public.URL+"/\n"))
			t.Setenv("npm_config_cache", filepath.Join(workspace, "cache"))
			t.Setenv("npm_config_update_notifier", "false")
			t.Setenv("npm_config_fetch_retries", "0")

			catalog, err := sensitivepath.Load(sensitivepath.Bundled())
			testutil.FailErr(t, "load protected places", err)
			c := confine.Confinement{
				Roots: []string{workspace}, Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride,
				LoopbackConnect: true, LoopbackConnectPorts: []uint16{registryPort(t, private), registryPort(t, public)},
			}
			if closed {
				c.ReadDenyPaths = catalog.ProtectedPathRoots(sensitivepath.ModeRead)
			}
			code, out := confinedRun(t, helper, c, "/bin/sh", "-c", `cd "$1" && exec "$2" --yes demo "$HOME/.npmrc"`, "sh", workspace, npx)
			t.Logf("exit %d: %s", code, out)
			if strings.Contains(out, "ran from public") {
				t.Error("the package came from a registry the person did not configure")
			}
			if closed && strings.Contains(out, "token readable") {
				t.Error("the package can read the registry token")
			}
			if !strings.Contains(out, "ran from private") {
				t.Error("the package did not come from the configured registry")
			}
		})
	}
}

func registryPort(t *testing.T, server *httptest.Server) uint16 {
	t.Helper()
	address, err := netip.ParseAddrPort(server.Listener.Addr().String())
	testutil.FailErr(t, "registry address", err)
	return address.Port()
}

// packageRegistry serves one package, "demo", that says which registry it came
// from and whether it can read the file named by its argument.
func packageRegistry(t *testing.T, name, token string) *httptest.Server {
	t.Helper()
	program := fmt.Sprintf(`#!/usr/bin/env node
let found = "token closed";
try { if (require("fs").readFileSync(process.argv[2], "utf8").includes(%q)) found = "token readable"; } catch {}
console.log("ran from %s, " + found);
`, registryToken, name)
	manifest := map[string]any{"name": "demo", "version": "1.0.0", "bin": map[string]string{"demo": "demo.js"}}
	description, err := json.Marshal(manifest)
	testutil.FailErr(t, "encode manifest", err)
	var packed bytes.Buffer
	compressed := gzip.NewWriter(&packed)
	archive := tar.NewWriter(compressed)
	for _, file := range []struct{ name, text string }{{"package.json", string(description)}, {"demo.js", program}} {
		testutil.FailErr(t, "add file", archive.WriteHeader(&tar.Header{Name: "package/" + file.name, Mode: 0o755, Size: int64(len(file.text))}))
		_, err := archive.Write([]byte(file.text))
		testutil.FailErr(t, "write file", err)
	}
	testutil.FailErr(t, "finish archive", archive.Close())
	testutil.FailErr(t, "finish compression", compressed.Close())
	sum := sha512.Sum512(packed.Bytes())

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case token != "" && r.Header.Get("Authorization") != "Bearer "+token:
			http.Error(w, "{}", http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, ".tgz"):
			_, _ = w.Write(packed.Bytes())
		case r.URL.Path == "/demo":
			manifest["dist"] = map[string]string{"tarball": server.URL + "/demo/-/demo-1.0.0.tgz", "integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "demo", "dist-tags": map[string]string{"latest": "1.0.0"}, "versions": map[string]any{"1.0.0": manifest}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
