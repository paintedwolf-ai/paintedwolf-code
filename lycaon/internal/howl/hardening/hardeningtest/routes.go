// Package hardeningtest provides test-only F1/F2 route registry and SQLite
// engine-hardening verification helpers over internal/howl/hardening.
package hardeningtest

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/hardening"
)

var allRouteIDs = []hardening.RouteID{
	hardening.RouteSQLite3,
	hardening.RoutePython,
	hardening.RouteSavedView,
	hardening.RouteWait,
	hardening.RouteSubscribe,
}

// AllRouteIDs returns the closed set of agent SQL route identifiers.
func AllRouteIDs() []hardening.RouteID { return slices.Clone(allRouteIDs) }

// Registry stores isolated agent SQL route constructors for test controls.
type Registry struct {
	mu     sync.RWMutex
	routes map[hardening.RouteID]hardening.Route
}

// NewRegistry returns an empty route registry.
func NewRegistry() *Registry {
	return &Registry{routes: map[hardening.RouteID]hardening.Route{}}
}

// Register adds route to r, rejecting unknown IDs, nil constructors, and duplicates.
func (r *Registry) Register(route hardening.Route) error {
	if !hardening.ValidRouteID(route.ID) {
		return fmt.Errorf("unknown agent SQL route %q", route.ID)
	}
	if route.Open == nil {
		return fmt.Errorf("agent SQL route %q has nil constructor", route.ID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.routes[route.ID]; exists {
		return fmt.Errorf("agent SQL route %q already registered", route.ID)
	}
	r.routes[route.ID] = route
	return nil
}

// Lookup returns the registered route for id, if present.
func (r *Registry) Lookup(id hardening.RouteID) (hardening.Route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	route, ok := r.routes[id]
	return route, ok
}

// Routes returns all registered routes in canonical RouteID order.
func (r *Registry) Routes() []hardening.Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]hardening.Route, 0, len(r.routes))
	for _, id := range allRouteIDs {
		if route, ok := r.routes[id]; ok {
			out = append(out, route)
		}
	}
	return out
}

// RequireNonEmpty returns all registered routes or an error if none are registered.
func (r *Registry) RequireNonEmpty() ([]hardening.Route, error) {
	routes := r.Routes()
	if len(routes) == 0 {
		return nil, errors.New("agent SQL route registry is empty")
	}
	return routes, nil
}

// Routes returns all routes registered in the shared hardening registry.
func Routes() []hardening.Route { return hardening.Policy().Routes }

// RequireRoutes returns all shared routes or fails if the registry is empty.
func RequireRoutes() ([]hardening.Route, error) {
	routes := Routes()
	if len(routes) == 0 {
		return nil, errors.New("agent SQL route registry is empty")
	}
	return routes, nil
}

// LookupRoute looks up a route in the shared hardening registry.
func LookupRoute(id hardening.RouteID) (hardening.Route, bool) {
	for _, route := range Routes() {
		if route.ID == id {
			return route, true
		}
	}
	return hardening.Route{}, false
}
