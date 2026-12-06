//go:build linux

package hostpower

import (
	"context"
	"errors"
	"fmt"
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

type failingPortalProvider struct {
	checkErr   error
	acquireErr error
}

func (failingPortalProvider) Name() string                  { return "portal" }
func (p failingPortalProvider) Check(context.Context) error { return p.checkErr }
func (p failingPortalProvider) Acquire(context.Context) (Lease, error) {
	return nil, p.acquireErr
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
				acquireErr: errors.New("acquire portal inhibitor: Portal operation not allowed: Unable to open /proc/82968/root"),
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

func TestGnomeSessionFallbackSucceedsWhenPortalNotServedOnLegacyLogin1(t *testing.T) {
	path := fixtureBus(t)
	logind, reader := serveLogind(t, path, true)
	gnome := serveGnomeSession(t, path)

	connect := connectTo(path)
	layers := sleepLayers{
		system: login1Provider{connect: connect, semantics: &lockSemantics{}},
		session: sessionProviderChain{
			primary:  portalProvider{connect: connect, appID: testAppID, unitAppID: inOwnUnit},
			fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
		},
	}

	testutil.FailErr(t, "availability without portal", layers.availability(t.Context()))
	held, err := layers.acquire(t.Context())
	testutil.FailErr(t, "acquire without portal", err)
	if held.Provider() != "login1+gnome-session" {
		t.Fatalf("provider = %q, want login1+gnome-session", held.Provider())
	}
	gnome.mu.Lock()
	gotCookie := gnome.cookie
	gnome.mu.Unlock()
	if gotCookie != 1 {
		t.Fatalf("gnome-session cookie = %d, want 1", gotCookie)
	}
	testutil.FailErr(t, "release layered lease", held.Release())
	if !descriptorsClosed(t, logind, reader) {
		t.Fatal("release left login1 sleep lock descriptor open")
	}
}

func TestGnomeSessionFallbackDoesNotBypassPortalRefusalOrCancellation(t *testing.T) {
	t.Run("portal method NotAllowed refusal", func(t *testing.T) {
		path := fixtureBus(t)
		logind, reader := serveLogind(t, path, true)
		servePortal(t, path, true)
		gnome := serveGnomeSession(t, path)

		connect := connectTo(path)
		layers := sleepLayers{
			system: login1Provider{connect: connect, semantics: &lockSemantics{}},
			session: sessionProviderChain{
				primary:  portalProvider{connect: connect, appID: testAppID, unitAppID: inOwnUnit},
				fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
			},
		}

		held, err := layers.acquire(t.Context())
		if held != nil || err == nil || !strings.Contains(err.Error(), "inhibit denied") {
			t.Fatalf("refused portal lease=%v error=%v, want inhibit denied", held, err)
		}
		gnome.mu.Lock()
		gotCookie := gnome.cookie
		gnome.mu.Unlock()
		if gotCookie != 0 {
			t.Fatalf("fallback was called on explicit portal refusal (cookie=%d)", gotCookie)
		}
		if !descriptorsClosed(t, logind, reader) {
			t.Fatal("refused assertion left login1 sleep lock descriptor open")
		}
	})

	for _, responseCode := range []uint32{1, 2} {
		t.Run("portal response refusal", func(t *testing.T) {
			path := fixtureBus(t)
			logind, reader := serveLogind(t, path, true)
			portal := servePortal(t, path, false)
			portal.mu.Lock()
			portal.grant = responseCode
			portal.mu.Unlock()
			gnome := serveGnomeSession(t, path)

			connect := connectTo(path)
			layers := sleepLayers{
				system: login1Provider{connect: connect, semantics: &lockSemantics{}},
				session: sessionProviderChain{
					primary:  portalProvider{connect: connect, appID: testAppID, unitAppID: inOwnUnit},
					fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
				},
			}

			held, err := layers.acquire(t.Context())
			if held != nil || err == nil || !strings.Contains(err.Error(), "refused the inhibitor") {
				t.Fatalf("portal response %d lease=%v error=%v", responseCode, held, err)
			}
			gnome.mu.Lock()
			gotCookie := gnome.cookie
			gnome.mu.Unlock()
			if gotCookie != 0 {
				t.Fatalf("fallback was called on portal response %d (cookie=%d)", responseCode, gotCookie)
			}
			if !descriptorsClosed(t, logind, reader) {
				t.Fatal("refused assertion left login1 sleep lock descriptor open")
			}
		})
	}

	t.Run("dbus AccessDenied on check and acquire", func(t *testing.T) {
		path := fixtureBus(t)
		gnome := serveGnomeSession(t, path)
		accessDenied := dbus.NewError("org.freedesktop.DBus.Error.AccessDenied", []any{"policy denied"})
		connect := connectTo(path)

		chainCheck := sessionProviderChain{
			primary:  failingPortalProvider{checkErr: accessDenied},
			fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
		}
		if err := chainCheck.Check(t.Context()); reasonFor(chainCheck, err).Code != ReasonPermissionDenied {
			t.Fatalf("Check AccessDenied = %v (%+v), want ReasonPermissionDenied", err, reasonFor(chainCheck, err))
		}
		if held, err := chainCheck.Acquire(t.Context()); held != nil || reasonFor(chainCheck, err).Code != ReasonPermissionDenied {
			t.Fatalf("Acquire Check AccessDenied lease=%v err=%v", held, err)
		}

		chainAcquire := sessionProviderChain{
			primary:  failingPortalProvider{acquireErr: accessDenied},
			fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
		}
		if held, err := chainAcquire.Acquire(t.Context()); held != nil || reasonFor(chainAcquire, err).Code != ReasonPermissionDenied {
			t.Fatalf("Acquire AccessDenied lease=%v err=%v", held, err)
		}

		gnome.mu.Lock()
		gotCookie := gnome.cookie
		gnome.mu.Unlock()
		if gotCookie != 0 {
			t.Fatalf("fallback was called on AccessDenied (cookie=%d)", gotCookie)
		}
	})

	t.Run("caller cancellation", func(t *testing.T) {
		path := fixtureBus(t)
		gnome := serveGnomeSession(t, path)
		connect := connectTo(path)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		chain := sessionProviderChain{
			primary:  failingPortalProvider{checkErr: context.Canceled, acquireErr: context.Canceled},
			fallback: gnomeSessionProvider{connect: connect, appID: testAppID},
		}
		if err := chain.Check(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Check canceled = %v, want context.Canceled", err)
		}
		if held, err := chain.Acquire(ctx); held != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire canceled lease=%v err=%v, want context.Canceled", held, err)
		}
		gnome.mu.Lock()
		gotCookie := gnome.cookie
		gnome.mu.Unlock()
		if gotCookie != 0 {
			t.Fatalf("fallback was called on caller cancellation (cookie=%d)", gotCookie)
		}
	})
}

func TestGnomeSessionOwnerLossEndsLayeredLease(t *testing.T) {
	path := fixtureBus(t)
	logind, reader := serveLogind(t, path, true)
	gnome := serveGnomeSession(t, path)

	connect := connectTo(path)
	layers := sleepLayers{
		system: login1Provider{connect: connect, semantics: &lockSemantics{}},
		session: sessionProviderChain{
			primary: failingPortalProvider{
				acquireErr: errors.New("acquire portal inhibitor: Portal operation not allowed: Unable to open /proc/82968/root"),
			},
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

func TestGnomeSessionFallbackHandlesRealDBusAccessDeniedProcRoot(t *testing.T) {
	path := fixtureBus(t)
	logind, reader := serveLogind(t, path, true)
	gnome := serveGnomeSession(t, path)
	connect := connectTo(path)

	procRootAccessDenied := dbus.Error{
		Name: "org.freedesktop.DBus.Error.AccessDenied",
		Body: []any{"Portal operation not allowed: Unable to open /proc/82569/root"},
	}
	layers := sleepLayers{
		system: login1Provider{connect: connect, semantics: &lockSemantics{}},
		session: sessionProviderChain{
			primary:  failingPortalProvider{acquireErr: procRootAccessDenied},
			fallback: gnomeSessionProvider{connect: connect, appID: "dev.paintedwolf.code"},
		},
	}

	held, err := layers.acquire(t.Context())
	testutil.FailErr(t, "acquire on real AccessDenied /proc/<pid>/root", err)
	if held.Provider() != "login1+gnome-session" {
		t.Fatalf("provider = %q, want login1+gnome-session", held.Provider())
	}
	testutil.FailErr(t, "release", held.Release())
	select {
	case cookie := <-gnome.uninhibited:
		if cookie != 1 {
			t.Fatalf("uninhibited cookie = %d, want 1", cookie)
		}
	case <-t.Context().Done():
		t.Fatal("release did not uninhibit gnome-session")
	}
	if !descriptorsClosed(t, logind, reader) {
		t.Fatal("release left login1 sleep lock descriptor open")
	}

	// Positive control: wrapped value and pointer *dbus.Error with exact attribution message also fall back.
	wrappedValueErr := fmt.Errorf("portal inhibit: %w", procRootAccessDenied)
	if !shouldFallbackSession(t.Context(), portalProvider{}, wrappedValueErr) {
		t.Fatal("wrapped dbus.Error AccessDenied with exact /proc/<pid>/root attribution message must fall back")
	}
	var ptrErr error = &dbus.Error{
		Name: "org.freedesktop.DBus.Error.AccessDenied",
		Body: []any{"Portal operation not allowed: Unable to open /proc/82569/root"},
	}
	if !shouldFallbackSession(t.Context(), portalProvider{}, fmt.Errorf("portal inhibit: %w", ptrErr)) {
		t.Fatal("wrapped *dbus.Error AccessDenied with exact /proc/<pid>/root attribution message must fall back")
	}

	// Negative control: generic AccessDenied without /proc/<pid>/root must NOT fall back.
	policyDenied := dbus.Error{
		Name: "org.freedesktop.DBus.Error.AccessDenied",
		Body: []any{"Policy denied"},
	}
	if shouldFallbackSession(t.Context(), portalProvider{}, policyDenied) {
		t.Fatal("generic AccessDenied policy refusal must not fall back to gnome-session")
	}

	// Negative control: AccessDenied policy refusal carrying diagnostic-looking /proc/<pid>/root text
	// (not the exact complete portal attribution message) must NOT fall back.
	policyDeniedWithProcText := dbus.Error{
		Name: "org.freedesktop.DBus.Error.AccessDenied",
		Body: []any{"Policy denied: Unable to open /proc/82569/root"},
	}
	if shouldFallbackSession(t.Context(), portalProvider{}, policyDeniedWithProcText) {
		t.Fatal("AccessDenied policy refusal with diagnostic /proc/<pid>/root text must not fall back")
	}

	// Negative control: unrelated typed refusal carrying attribution-like text must NOT fall back.
	authFailedWithProcText := dbus.Error{
		Name: "org.freedesktop.DBus.Error.AuthFailed",
		Body: []any{"Unable to open /proc/82569/root"},
	}
	if shouldFallbackSession(t.Context(), portalProvider{}, authFailedWithProcText) {
		t.Fatal("AuthFailed with /proc/<pid>/root text must not fall back to gnome-session")
	}
	typedPermDeniedWithProcText := unavailable(ReasonPermissionDenied, "Unable to open /proc/82569/root")
	if shouldFallbackSession(t.Context(), portalProvider{}, typedPermDeniedWithProcText) {
		t.Fatal("non-DBus typed ReasonPermissionDenied with /proc/<pid>/root text must not fall back")
	}

	// Negative control: typed cancellation carrying attribution-like text must stay terminal.
	canceledWithProcText := unavailable(ReasonCanceled, "Unable to open /proc/82569/root")
	if shouldFallbackSession(t.Context(), portalProvider{}, canceledWithProcText) {
		t.Fatal("ReasonCanceled with /proc/<pid>/root text must not fall back to gnome-session")
	}
}
