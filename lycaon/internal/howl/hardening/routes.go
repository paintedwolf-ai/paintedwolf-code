package hardening

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// RouteID identifies one route that executes agent SQL on a managed SQLite connection.
type RouteID string

const (
	RouteSQLite3   RouteID = "sqlite3"
	RoutePython    RouteID = "python"
	RouteSavedView RouteID = "saved_view"
	RouteWait      RouteID = "wait"
	RouteSubscribe RouteID = "subscribe"
)

var allRouteIDs = []RouteID{
	RouteSQLite3,
	RoutePython,
	RouteSavedView,
	RouteWait,
	RouteSubscribe,
}

// AllRouteIDs returns the closed set of agent SQL route identifiers.
func AllRouteIDs() []RouteID { return slices.Clone(allRouteIDs) }

// ValidRouteID reports whether id is a declared agent SQL route.
func ValidRouteID(id RouteID) bool { return slices.Contains(allRouteIDs, id) }

// LiveConnection exposes a route's live managed SQLite connection to invariant
// checks. RawConn provides direct SQLite introspection (sqlite3_limit,
// pragma_function_list, pragma_module_list, PRAGMA readbacks); Eval runs a SQL
// statement through the route's real admission, authorizer, and execution path.
type LiveConnection struct {
	Route   RouteID
	RawConn *sql.Conn
	Eval    func(ctx context.Context, statement string) error
	Close   func() error
}

// Route binds a declared RouteID to its managed-connection test constructor.
type Route struct {
	ID   RouteID
	Open func(ctx context.Context) (*LiveConnection, error)
}

// Registry stores typed agent SQL route constructors for F1 and F2 enumeration.
type Registry struct {
	mu     sync.RWMutex
	routes map[RouteID]Route
}

// NewRegistry returns an empty route registry.
func NewRegistry() *Registry {
	return &Registry{routes: map[RouteID]Route{}}
}

// Register adds r to the registry, rejecting unknown IDs, nil constructors, and duplicates.
func (r *Registry) Register(route Route) error {
	if !ValidRouteID(route.ID) {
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
func (r *Registry) Lookup(id RouteID) (Route, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	route, ok := r.routes[id]
	return route, ok
}

// Routes returns all registered routes in canonical RouteID order.
func (r *Registry) Routes() []Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Route, 0, len(r.routes))
	for _, id := range allRouteIDs {
		if route, ok := r.routes[id]; ok {
			out = append(out, route)
		}
	}
	return out
}

// RequireNonEmpty returns all registered routes or an error if none are registered.
func (r *Registry) RequireNonEmpty() ([]Route, error) {
	routes := r.Routes()
	if len(routes) == 0 {
		return nil, errors.New("agent SQL route registry is empty")
	}
	return routes, nil
}

var defaultRegistry = NewRegistry()

// RegisterRoute adds route to the shared route registry and panics on misregistration.
func RegisterRoute(route Route) {
	if err := defaultRegistry.Register(route); err != nil {
		panic(err)
	}
}

// Routes returns all routes registered in the shared route registry.
func Routes() []Route { return defaultRegistry.Routes() }

// RequireRoutes returns all shared routes or fails if the registry is empty.
func RequireRoutes() ([]Route, error) { return defaultRegistry.RequireNonEmpty() }

// LookupRoute looks up a route in the shared route registry.
func LookupRoute(id RouteID) (Route, bool) { return defaultRegistry.Lookup(id) }
