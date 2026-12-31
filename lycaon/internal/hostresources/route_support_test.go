package hostresources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func fixtureSupportedRoutes() confine.RouteSupport {
	return confine.RouteSupport{ProcessSandbox: true, UnixSocketGrants: true, UnixDatagrams: true, DirectIP: true}
}

func TestCatalogRouteSupportTracksBoundary(t *testing.T) {
	ambient := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected ambient loopback HTTP probe to %s", r.URL.String())
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ambient.Close)

	service := stockServiceWithDaemons(t)
	service.builtinDefs = append(service.builtinDefs,
		Definition{
			ID: "test-direct", Label: "Direct fixture", Surfaces: []ExecutionSurface{SurfaceProcessExec},
			Realizations: []Realization{{
				Discover:    Expression{Executable: &ExecutableProbe{Names: []string{"docker"}}},
				Connections: []ConnectionTemplate{{Mode: ConnectionDirectIP, Target: "127.0.0.1"}},
			}},
		},
		Definition{
			ID: "test-ambient-http", Label: "Ambient HTTP fixture", Surfaces: []ExecutionSurface{SurfaceProcessExec},
			Realizations: []Realization{{
				Discover: Expression{LoopbackHTTP: &LoopbackHTTPProbe{URLs: []string{ambient.URL}}},
			}},
		},
	)
	var routes confine.RouteSupport
	service.routeSupport = func() confine.RouteSupport { return routes }
	for _, tc := range []struct {
		name    string
		support confine.RouteSupport
		want    HostSupport
	}{
		{"unavailable", confine.RouteSupport{}, HostUnsupported},
		{"available", confine.RouteSupport{ProcessSandbox: true, UnixSocketGrants: true, DirectIP: true}, HostSupported},
		{"unavailable again", confine.RouteSupport{}, HostUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes = tc.support
			snapshot := service.Snapshot(t.Context(), false)
			if snapshot.Routes != routes {
				t.Fatalf("snapshot routes = %+v, want %+v", snapshot.Routes, routes)
			}
			for _, id := range []string{"docker", "podman", "test-direct"} {
				state, found := snapshotState(snapshot, id)
				if !found || state.Status != StatusAvailable || state.HostSupport != tc.want {
					t.Fatalf("%s: found=%t status=%s support=%s, want available/%s", id, found, state.Status, state.HostSupport, tc.want)
				}
			}
		})
	}
}

func TestLinuxDockerActionResolvesItsDaemonSocket(t *testing.T) {
	home := t.TempDir()
	service, err := NewService(t.TempDir())
	testutil.FailErr(t, "new service", err)
	service.env.platform = "linux"
	service.routeSupport = func() confine.RouteSupport { return confine.RouteSupport{UnixSocketGrants: true} }
	service.env.homeDir = home
	service.env.runtimeDir = ""
	socket := filepath.Join(home, ".docker", "run", "docker.sock")
	service.env.lookPath = func(name string) (string, error) {
		if name == "docker" {
			return "/usr/bin/docker", nil
		}
		return "", os.ErrNotExist
	}
	service.env.stat = func(path string) (os.FileInfo, error) {
		if path != socket {
			return nil, os.ErrNotExist
		}
		info, statErr := os.Stat(home)
		if statErr != nil {
			return nil, statErr
		}
		return fakeFileInfo{FileInfo: info, mode: os.ModeSocket}, nil
	}

	resolution, unmet := service.ResolveAction(context.Background(), []string{"docker"}, ProjectContext{}, []ExecutionSurface{SurfaceProcessExec})
	if len(unmet) != 0 {
		t.Fatalf("docker unmet on linux: %v", unmet)
	}
	services := resolution.Connections.LocalServices
	if len(services) != 1 || services[0].Transport != LocalServiceUnixSocket || services[0].Target != socket {
		t.Fatalf("local services = %+v, want the discovered daemon socket", services)
	}
	if len(resolution.ClientEnv) != 1 || !strings.HasPrefix(resolution.ClientEnv[0], "DOCKER_HOST=") {
		t.Fatalf("client env = %v, want DOCKER_HOST bound to the reviewed socket", resolution.ClientEnv)
	}
}

// stockServiceWithDaemons discovers the Linux catalog with client and socket fixtures.
func stockServiceWithDaemons(t *testing.T) *Service {
	t.Helper()
	home := t.TempDir()
	service, err := NewService(t.TempDir())
	testutil.FailErr(t, "new service", err)
	service.env.platform = "linux"
	service.env.homeDir = home
	service.env.runtimeDir = ""
	service.env.lookPath = func(name string) (string, error) {
		if name == "docker" || name == "podman" {
			return filepath.Join("/usr/local/bin", name), nil
		}
		return "", os.ErrNotExist
	}
	service.env.stat = func(path string) (os.FileInfo, error) {
		info, statErr := os.Stat(home)
		if statErr != nil {
			return nil, statErr
		}
		return fakeFileInfo{FileInfo: info, mode: os.ModeSocket}, nil
	}
	service.env.namedPipeAvailable = func(string) (bool, error) { return true, nil }
	service.env.httpClient = func(timeout time.Duration) *http.Client {
		return &http.Client{
			Timeout: timeout,
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("loopback HTTP probes isolated in test")
			}),
		}
	}
	return service
}

func snapshotState(snapshot Snapshot, id string) (State, bool) {
	for _, state := range snapshot.Resources {
		if state.ID == id {
			return state, true
		}
	}
	return State{}, false
}
