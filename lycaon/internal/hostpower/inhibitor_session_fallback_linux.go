//go:build linux

package hostpower

import (
	"context"
	"fmt"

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

// sessionProviderChain tries primary (desktop portal) first and falls back to
// secondary (direct desktop session manager) when the portal is unavailable or
// refuses a non-dumpable protected process (/proc/<pid>/root unreadable).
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
	if c.fallback != nil && c.fallback.Check(ctx) == nil {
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
	if c.fallback != nil {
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
