// Package hardeningtest provides test-only F1/F2 route registry and SQLite
// engine-hardening verification helpers over internal/howl/hardening.
package hardeningtest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/hardening"
)

// AllRouteIDs returns every route ID declared in the authoritative route catalog.
func AllRouteIDs() []hardening.RouteID {
	catalog := hardening.Policy().Routes
	out := make([]hardening.RouteID, 0, len(catalog))
	for _, r := range catalog {
		out = append(out, r.ID)
	}
	return out
}

// ActiveRouteIDs returns the authoritative list of routes active at this revision.
func ActiveRouteIDs() []hardening.RouteID {
	catalog := hardening.Policy().Routes
	var out []hardening.RouteID
	for _, r := range catalog {
		if r.Active {
			out = append(out, r.ID)
		}
	}
	return out
}

// ValidRouteID reports whether id is declared in the authoritative route catalog.
func ValidRouteID(id hardening.RouteID) bool {
	return slices.Contains(AllRouteIDs(), id)
}

// LiveConnection exposes a route's live managed SQLite connection to invariant
// checks. RawConn provides direct SQLite introspection (sqlite3_limit,
// pragma_function_list, pragma_module_list, PRAGMA readbacks); Eval runs a SQL
// statement through the route's real admission, authorizer, and execution path
// and returns captured output plus any refusal error.
type LiveConnection struct {
	Route             hardening.RouteID
	RawConn           *sql.Conn
	KnownGoodSQL      string
	WantKnownGood     string
	Eval              func(ctx context.Context, statement string) (string, error)
	VerifyAdmission   func(err error) error
	VerifyFileRefusal func(err error) error
	VerifyMissing     func(err error) error
	Close             func() error
}

// Route binds a declared RouteID to its live managed-connection constructor.
type Route struct {
	ID   hardening.RouteID
	Open func(ctx context.Context) (*LiveConnection, error)
}

// Registry stores typed agent SQL route constructors for exact active-route verification.
type Registry struct {
	mu     sync.RWMutex
	routes map[hardening.RouteID]Route
}

// NewRegistry returns an empty route registry.
func NewRegistry() *Registry {
	return &Registry{routes: map[hardening.RouteID]Route{}}
}

// Register adds route to r, rejecting unknown IDs, nil constructors, and duplicates.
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

// Routes returns all registered routes in canonical catalog order.
func (r *Registry) Routes() []Route {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Route, 0, len(r.routes))
	for _, id := range AllRouteIDs() {
		if route, ok := r.routes[id]; ok {
			out = append(out, route)
		}
	}
	return out
}

// RequireExactActive asserts that r holds exact 1-to-1 coverage of expected:
// every expected active route must be registered and no unexpected route may
// be present. Removing any active route fails.
func (r *Registry) RequireExactActive(expected []hardening.RouteID) ([]Route, error) {
	if len(expected) == 0 {
		return nil, errors.New("expected active route list is empty")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	wantSet := make(map[hardening.RouteID]bool, len(expected))
	var missing []string
	for _, id := range expected {
		if !ValidRouteID(id) {
			return nil, fmt.Errorf("expected unknown route %q", id)
		}
		wantSet[id] = true
		if _, ok := r.routes[id]; !ok {
			missing = append(missing, string(id))
		}
	}
	var extra []string
	for id := range r.routes {
		if !wantSet[id] {
			extra = append(extra, string(id))
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		return nil, fmt.Errorf("active route coverage mismatch: missing=[%s] extra=[%s]",
			strings.Join(missing, ","), strings.Join(extra, ","))
	}
	out := make([]Route, 0, len(expected))
	for _, id := range AllRouteIDs() {
		if wantSet[id] {
			out = append(out, r.routes[id])
		}
	}
	return out, nil
}
