//go:build linux

package hostpower

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/godbus/dbus/v5"
)

const (
	gnomeSessionName = "org.gnome.SessionManager"
	gnomeSessionPath = dbus.ObjectPath("/org/gnome/SessionManager")
	// gnomeSessionFlagSuspend inhibits suspending the session or computer only;
	// idle/screen-saver inhibition (8) is intentionally not requested.
	gnomeSessionFlagSuspend = uint32(4)
)

// gnomeSessionProvider inhibits session suspend through org.gnome.SessionManager.
// Unlike xdg-desktop-portal's Inhibit interface, gnome-session does not inspect
// /proc/<pid>/root, so it succeeds for non-dumpable protected launches (pw-launch)
// on Ubuntu 24.04 (systemd 255) where login1 lacks block-weak.
type gnomeSessionProvider struct {
	connect busConnector
	appID   string
}

func (gnomeSessionProvider) Name() string { return "gnome-session" }

func (p gnomeSessionProvider) Check(ctx context.Context) error {
	bus, err := p.connect(ctx)
	if err != nil {
		return unavailable(ReasonBusUnreachable, "session bus unreachable: %w", err)
	}
	defer func() { _ = bus.Close() }()
	return nameAvailableOn(ctx, bus, gnomeSessionName)
}

func (p gnomeSessionProvider) Acquire(ctx context.Context) (Lease, error) {
	service, err := openSessionService(ctx, p.connect, gnomeSessionName)
	if err != nil {
		return nil, err
	}
	appID := p.appID
	if appID == "" {
		appID = "Painted Wolf Code"
	}
	var cookie uint32
	err = service.bus.Object(service.owner, gnomeSessionPath).CallWithContext(
		ctx,
		gnomeSessionName+".Inhibit",
		0,
		appID,
		uint32(0),
		"Active work",
		gnomeSessionFlagSuspend,
	).Store(&cookie)
	if err != nil {
		_ = service.bus.Close()
		return nil, fmt.Errorf("acquire gnome-session inhibitor: %w", err)
	}
	release := func(releaseCtx context.Context) error {
		return service.bus.Object(service.owner, gnomeSessionPath).CallWithContext(
			releaseCtx,
			gnomeSessionName+".Uninhibit",
			0,
			cookie,
		).Err
	}
	return newSessionLease(service, p.Name(), release, ""), nil
}

// procRootAttributionPattern matches xdg-desktop-portal's failure to read
// /proc/<pid>/root for a non-dumpable protected process (PR_SET_DUMPABLE=0).
var procRootAttributionPattern = regexp.MustCompile(`Unable to open /proc/[0-9]+/root\b`)

// portalProcRootAccessDeniedPattern matches the exact complete D-Bus error
// message xdg-desktop-portal emits when it cannot open /proc/<pid>/root for a
// non-dumpable protected process.
var portalProcRootAccessDeniedPattern = regexp.MustCompile(`^Portal operation not allowed: Unable to open /proc/[0-9]+/root$`)

func callDBusError(err error) (dbus.Error, bool) {
	var value dbus.Error
	if errors.As(err, &value) {
		return value, true
	}
	var pointer *dbus.Error
	if errors.As(err, &pointer) && pointer != nil {
		return *pointer, true
	}
	return dbus.Error{}, false
}

// isPortalProcRootAccessDenied reports whether err is the exact typed D-Bus
// AccessDenied error xdg-desktop-portal emits when it cannot read
// /proc/<pid>/root for a non-dumpable protected process.
func isPortalProcRootAccessDenied(err error) bool {
	if callErrorName(err) != "org.freedesktop.DBus.Error.AccessDenied" {
		return false
	}
	dbusErr, ok := callDBusError(err)
	if !ok {
		return false
	}
	return portalProcRootAccessDeniedPattern.MatchString(dbusErr.Error())
}

// shouldFallbackSession reports whether a primary session-provider error reflects
// an unavailable provider or protected-launch attribution incompatibility rather
// than an explicit policy/user refusal or caller cancellation.
func shouldFallbackSession(ctx context.Context, primary provider, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	switch reasonFor(primary, err).Code {
	case ReasonNotServed, ReasonUnsupportedOperation, ReasonNoApplicationID:
		return true
	case ReasonPermissionDenied:
		return isPortalProcRootAccessDenied(err)
	case ReasonCanceled,
		ReasonBusUnreachable, ReasonNoDescriptorPassing, ReasonOwnUserOverride, ReasonPlatform:
		return false
	case ReasonDisconnected:
		switch callErrorName(err) {
		case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner":
			return true
		}
		return false
	case ReasonQueryFailed:
		return procRootAttributionPattern.MatchString(err.Error())
	}
	return false
}

// sessionProviderChain tries primary (desktop portal) first and falls back to
// secondary (direct desktop session manager) only when the portal is
// unavailable or cannot attribute a non-dumpable protected process
// (/proc/<pid>/root unreadable). Explicit policy/user refusals and caller
// cancellation stay errors.
type sessionProviderChain struct {
	primary  provider
	fallback provider
}

func (c sessionProviderChain) Name() string { return c.primary.Name() }

func (c sessionProviderChain) Check(ctx context.Context) error {
	primaryErr := c.primary.Check(ctx)
	if primaryErr == nil {
		return nil
	}
	if c.fallback != nil && shouldFallbackSession(ctx, c.primary, primaryErr) && c.fallback.Check(ctx) == nil {
		return nil
	}
	return primaryErr
}

func (c sessionProviderChain) Acquire(ctx context.Context) (Lease, error) {
	var primaryErr error
	if err := c.primary.Check(ctx); err != nil {
		primaryErr = err
	} else {
		held, err := c.primary.Acquire(ctx)
		if err == nil {
			return held, nil
		}
		primaryErr = err
	}
	if c.fallback != nil && shouldFallbackSession(ctx, c.primary, primaryErr) {
		if err := c.fallback.Check(ctx); err == nil {
			held, err := c.fallback.Acquire(ctx)
			if err == nil {
				return held, nil
			}
			return nil, fmt.Errorf("%w; %s: %w", primaryErr, c.fallback.Name(), err)
		}
	}
	return nil, primaryErr
}
