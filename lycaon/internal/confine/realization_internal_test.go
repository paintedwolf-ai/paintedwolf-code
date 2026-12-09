package confine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A root below an aliased directory is registered under both spellings
// exactly when the platform declares the alias.
func TestWriteRootsFollowTheDeclaredPathAliases(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(t.TempDir(), "state"))
	base := t.TempDir()
	target := filepath.Join(base, "target")
	testutil.FailErr(t, "create alias target", os.MkdirAll(filepath.Join(target, "project"), 0o755))
	link := filepath.Join(base, "link")
	testutil.FailErr(t, "create alias link", os.Symlink(target, link))
	canonical := fspath.CanonicalPath(filepath.Join(target, "project"))
	viaLink := filepath.Join(link, "project")
	alias := pathAlias{Link: link, Target: fspath.CanonicalPath(target)}
	for _, aliases := range [][]pathAlias{nil, {alias}, platformRealization.pathAliases} {
		roots, err := filesystemRoots("", []string{viaLink}, nil, "", nil, aliases)
		testutil.FailErr(t, "admit write roots", err)
		if !slices.Contains(roots, canonical) {
			t.Fatalf("aliases %v: canonical root missing from %v", aliases, roots)
		}
		if got, want := slices.Contains(roots, viaLink), slices.Contains(aliases, alias); got != want {
			t.Fatalf("aliases %v: link spelling registered %v, want %v (%v)", aliases, got, want, roots)
		}
	}
}

// The xcrun cache moves into the session scratch only where the platform
// declares the cache.
func TestXcrunCacheFollowsThePlatformRealization(t *testing.T) {
	scratch := t.TempDir()
	c := Confinement{Workspaces: WorkspaceRoots{SessionScratch: scratch}}
	base := []string{"PATH=/bin"}
	for _, platform := range []realization{{}, {xcrunCache: true}, platformRealization} {
		env := withXcrunCacheEnv(base, c, platform)
		moved := slices.ContainsFunc(env, func(entry string) bool { return strings.HasPrefix(entry, "xcrun_db=") })
		if moved != platform.xcrunCache {
			t.Fatalf("xcrun cache %v moved %v: %q", platform.xcrunCache, moved, env)
		}
	}
}

// A Seatbelt profile admits a socket grant only in the realization its
// adapter declares: a host-served endpoint for a retained object, or the
// kernel pathname otherwise.
func TestSeatbeltSocketGrantFollowsTheAdapter(t *testing.T) {
	for _, endpoint := range []bool{false, true} {
		for _, mode := range []socketref.Enforcement{socketref.KernelPathname, socketref.RetainedObject} {
			for _, served := range []bool{false, true} {
				binding := socketref.Binding{Enforcement: mode}
				if mode == socketref.RetainedObject {
					binding.ID = "reference"
				}
				c := Confinement{SocketGrants: []SocketGrant{{ApprovedPath: "/run/service.sock", ResolvedPath: "/run/service.sock", Binding: binding}}}
				if served {
					c.socketEndpoints = map[string]string{
						socketEndpointKey(binding, "unix"):     "/run/endpoint/stream",
						socketEndpointKey(binding, "unixgram"): "/run/endpoint/datagram",
					}
				}
				_, err := renderSeatbeltProfile(c, socketref.Adapter{CommandEndpoint: endpoint})
				admitted := (endpoint && mode == socketref.RetainedObject && served) || (!endpoint && mode == socketref.KernelPathname)
				var refused *SocketResolveError
				if admitted != (err == nil) || (err != nil && !errors.As(err, &refused)) {
					t.Fatalf("endpoint %v mode %s served %v: %v", endpoint, mode, served, err)
				}
			}
		}
	}
}
