package confine_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha512"
	"encoding/base64"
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
	"github.com/lycaon/lycaon/internal/packageexec"
	"github.com/lycaon/lycaon/internal/testutil"
)

const registryToken = "made-up-registry-token"

// A real npx run takes each name from the registry the person's settings give
// it, or does not run it, while the file with the token is closed to it. Every
// registry here offers the same two names, as they do when somebody publishes
// a private name elsewhere.
func TestPackageComesFromTheConfiguredRegistryWhileItsTokenIsClosed(t *testing.T) {
	helper := requireLiveBoundary(t)
	npx, err := exec.LookPath("npx")
	if err != nil {
		t.Skip("npx is not installed")
	}
	private, signedIn, public := packageRegistry(t, "private", ""), packageRegistry(t, "private", registryToken), packageRegistry(t, "public", "")
	signIn := func(server *httptest.Server) string {
		return strings.TrimPrefix(server.URL, "http:") + "/:_authToken=" + registryToken + "\n"
	}
	tests := map[string]struct {
		settings string
		// unnamed reports that the run is refused until it names registry.
		unnamed  bool
		registry *httptest.Server
		want     string
	}{
		"open registry":           {settings: "registry=" + private.URL + "/\n" + signIn(private), unnamed: true, registry: private, want: "demo from private, part from private, token closed"},
		"registry with a sign-in": {settings: "registry=" + signedIn.URL + "/\n" + signIn(signedIn), unnamed: true, registry: signedIn},
		"scope of a dependency":   {settings: "@own:registry=" + private.URL + "/\n" + signIn(private), registry: public, want: "demo from public, part from private, token closed"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			workspace := filepath.Join(home, "project")
			testutil.FailErr(t, "create project", os.MkdirAll(workspace, 0o700))
			t.Chdir(workspace)
			write := func(path, text string) string {
				testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o600))
				return path
			}
			write(filepath.Join(workspace, "package.json"), `{"name":"project","version":"1.0.0"}`)
			settings := write(filepath.Join(home, ".npmrc"), test.settings)

			service, err := packageexec.NewService()
			testutil.FailErr(t, "load package check", err)
			check := func(args ...string) *packageexec.Execution {
				got, err := service.Preflight(t.Context(), map[string]any{"command": "npx " + strings.Join(args, " ")}, workspace, workspace)
				testutil.FailErr(t, "check package run", err)
				if got == nil {
					t.Fatal("the package run was not recognized")
				}
				return got
			}
			if test.unnamed {
				if got := check("--yes", "demo", settings); got.RegistryRefusal == nil || got.RegistryRefusal.Reason != packageexec.RegistryNotNamed {
					t.Fatalf("without the registry: %+v, want a refusal", got.RegistryRefusal)
				}
			}
			args := []string{"--yes", "--registry", test.registry.URL + "/", "demo", settings}
			checked := check(args...)
			if checked.RegistryRefusal != nil {
				t.Fatalf("with the registry: %+v", checked.RegistryRefusal)
			}

			// Stands for the public registry npm falls back to.
			t.Setenv("npm_config_globalconfig", write(filepath.Join(home, "global-settings"), "registry="+public.URL+"/\n"))
			t.Setenv("npm_config_cache", filepath.Join(workspace, "cache"))
			t.Setenv("npm_config_update_notifier", "false")
			t.Setenv("npm_config_fetch_retries", "0")
			for _, entry := range checked.Environment {
				variable, value, _ := strings.Cut(entry, "=")
				t.Setenv(variable, value)
			}
			code, out := confinedRun(t, helper, confine.Confinement{
				Roots: []string{workspace}, Network: confine.NetworkDeny, EgressOff: confine.EgressOffOverride,
				LoopbackConnect: true, LoopbackConnectPorts: []uint16{registryPort(t, private), registryPort(t, signedIn), registryPort(t, public)},
				ReadDenyPaths: checked.SensitiveReads,
			}, npx, args...)
			t.Logf("exit %d: %s", code, out)
			switch {
			case test.want == "" && (code == 0 || strings.Contains(out, "demo from")):
				t.Error("a package ran although its registry needs the closed sign-in")
			case !strings.Contains(out, test.want):
				t.Errorf("want %q", test.want)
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

// packageRegistry serves "demo" and its dependency "@own/part". Run with the
// path of a settings file, demo says which registry each came from and whether
// it can read the token there.
func packageRegistry(t *testing.T, name, token string) *httptest.Server {
	t.Helper()
	type served struct {
		manifest string
		packed   []byte
	}
	const demo, part = `"name":"demo","version":"1.0.0","bin":{"demo":"index.js"},"dependencies":{"@own/part":"1.0.0"}`, `"name":"@own/part","version":"1.0.0"`
	packages := map[string]served{
		"demo": {demo, packPackage(t, demo, fmt.Sprintf(`#!/usr/bin/env node
let found = "token closed";
try { if (require("fs").readFileSync(process.argv[2], "utf8").includes(%q)) found = "token readable"; } catch {}
console.log("demo from %s, part from " + require("@own/part") + ", " + found);
`, registryToken, name))},
		"@own/part": {part, packPackage(t, part, fmt.Sprintf("module.exports = %q;\n", name))},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wanted, _, archive := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/-/")
		found, ok := packages[wanted]
		switch {
		case token != "" && r.Header.Get("Authorization") != "Bearer "+token:
			http.Error(w, "{}", http.StatusUnauthorized)
		case !ok:
			http.NotFound(w, r)
		case archive:
			_, _ = w.Write(found.packed)
		default:
			sum := sha512.Sum512(found.packed)
			_, _ = fmt.Fprintf(w, `{"name":%q,"dist-tags":{"latest":"1.0.0"},"versions":{"1.0.0":{%s,"dist":{"tarball":"http://%s/%s/-/package-1.0.0.tgz","integrity":"sha512-%s"}}}}`,
				wanted, found.manifest, r.Host, wanted, base64.StdEncoding.EncodeToString(sum[:]))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func packPackage(t *testing.T, manifest, program string) []byte {
	t.Helper()
	var packed bytes.Buffer
	compressed := gzip.NewWriter(&packed)
	archive := tar.NewWriter(compressed)
	for _, file := range []struct{ name, text string }{{"package.json", "{" + manifest + "}"}, {"index.js", program}} {
		testutil.FailErr(t, "add file", archive.WriteHeader(&tar.Header{Name: "package/" + file.name, Mode: 0o755, Size: int64(len(file.text))}))
		_, err := archive.Write([]byte(file.text))
		testutil.FailErr(t, "write file", err)
	}
	testutil.FailErr(t, "finish archive", archive.Close())
	testutil.FailErr(t, "finish compression", compressed.Close())
	return packed.Bytes()
}
