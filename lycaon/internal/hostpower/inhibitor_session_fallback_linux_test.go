//go:build linux

package hostpower

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fixtureGnomeSession struct {
	mu          sync.Mutex
	appID       string
	flags       uint32
	cookie      uint32
	uninhibited chan uint32
	conn        *dbus.Conn
}

func (f *fixtureGnomeSession) Inhibit(appID string, toplevelXID uint32, reason string, flags uint32) (uint32, *dbus.Error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.appID = appID
	f.flags = flags
	f.cookie++
	return f.cookie, nil
}

func (f *fixtureGnomeSession) Uninhibit(cookie uint32) *dbus.Error {
	select {
	case f.uninhibited <- cookie:
	default:
	}
	return nil
}

func serveGnomeSession(t *testing.T, path string) *fixtureGnomeSession {
	t.Helper()
	conn, err := connectTo(path)(t.Context())
	testutil.FailErr(t, "connect gnome-session fixture", err)
	t.Cleanup(func() { _ = conn.Close() })

	fixture := &fixtureGnomeSession{uninhibited: make(chan uint32, 4), conn: conn}
	testutil.FailErr(t, "export gnome-session fixture", conn.Export(fixture, gnomeSessionPath, gnomeSessionName))
	ownName(t, conn, gnomeSessionName)
	return fixture
}

type failingPortalProvider struct{ err error }

func (failingPortalProvider) Name() string                      { return "portal" }
func (failingPortalProvider) Check(context.Context) error       { return nil }
func (p failingPortalProvider) Acquire(context.Context) (Lease, error) {
	return nil, p.err
}

func TestGnomeSessionFallbackSucceedsWhenPortalDeniesProcRootOnLegacyLogin1(t *testing.T) {
	path := fixtureBus(t)
	logind, reader := serveLogind(t, path, true)
	gnome := serveGnomeSession(t, path)

	connect := connectTo(path)
	layers := sleepLayers{
		system: login1Provider{connect: connect, semantics: &lockSemantics{}},
		session: sessionProviderChain{
			primary: failingPortalProvider{
				err: errors.New("acquire portal inhibitor: Portal operation not allowed: Unable to open /proc/82968/root"),
			},
			fallback: gnomeSessionProvider{connect: connect, appID: "dev.paintedwolf.code"},
		},
	}

	testutil.FailErr(t, "availability with gnome-session fallback", layers.availability(t.Context()))
	held, err := layers.acquire(t.Context())
	testutil.FailErr(t, "acquire with gnome-session fallback", err)
	if held.Provider() != "login1+gnome-session" {
		t.Fatalf("provider = %q, want login1+gnome-session", held.Provider())
	}
	gnome.mu.Lock()
	gotApp, gotFlags, gotCookie := gnome.appID, gnome.flags, gnome.cookie
	gnome.mu.Unlock()
	if gotApp != "dev.paintedwolf.code" || gotFlags != gnomeSessionFlagSuspend || gotCookie != 1 {
		t.Fatalf("gnome-session call = (app=%q, flags=%d, cookie=%d)", gotApp, gotFlags, gotCookie)
	}
	if !slices.Equal(modes(logind.recorded()), []string{"block"}) {
		t.Fatalf("login1 modes = %v", modes(logind.recorded()))
	}

	testutil.FailErr(t, "release layered lease", held.Release())
	select {
	case cookie := <-gnome.uninhibited:
		if cookie != gotCookie {
			t.Fatalf("uninhibited cookie = %d, want %d", cookie, gotCookie)
		}
	case <-t.Context().Done():
		t.Fatal("release did not call org.gnome.SessionManager.Uninhibit")
	}
	if !descriptorsClosed(t, logind, reader) {
		t.Fatal("release left login1 sleep lock descriptor open")
	}
}

func TestGnomeSessionOwnerLossEndsLayeredLease(t *testing.T) {
	path := fixtureBus(t)
	logind, reader := serveLogind(t, path, true)
	gnome := serveGnomeSession(t, path)

	connect := connectTo(path)
	layers := sleepLayers{
		system: login1Provider{connect: connect, semantics: &lockSemantics{}},
		session: sessionProviderChain{
			primary:  failingPortalProvider{err: errors.New("portal denied")},
			fallback: gnomeSessionProvider{connect: connect, appID: "dev.paintedwolf.code"},
		},
	}

	held, err := layers.acquire(t.Context())
	testutil.FailErr(t, "acquire", err)
	_ = gnome.conn.Close()

	select {
	case err := <-held.Done():
		if err == nil || !strings.Contains(err.Error(), "gnome-session") {
			t.Fatalf("done err = %v", err)
		}
	case <-t.Context().Done():
		t.Fatal("owner loss did not terminate layered lease")
	}
	if !descriptorsClosed(t, logind, reader) {
		t.Fatal("owner loss left login1 sleep lock descriptor open")
	}
}
