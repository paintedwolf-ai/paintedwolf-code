package hardening

import (
	"context"
	"database/sql"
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

var (
	registryMu     sync.RWMutex
	registryRoutes = map[RouteID]Route{}
)

// RegisterRoute adds route to the shared route registry and panics on misregistration.
func RegisterRoute(route Route) {
	if !ValidRouteID(route.ID) {
		panic(fmt.Sprintf("unknown agent SQL route %q", route.ID))
	}
	if route.Open == nil {
		panic(fmt.Sprintf("agent SQL route %q has nil constructor", route.ID))
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registryRoutes[route.ID]; exists {
		panic(fmt.Sprintf("agent SQL route %q already registered", route.ID))
	}
	registryRoutes[route.ID] = route
}

func registeredRoutes() []Route {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]Route, 0, len(registryRoutes))
	for _, id := range allRouteIDs {
		if route, ok := registryRoutes[id]; ok {
			out = append(out, route)
		}
	}
	return out
}
