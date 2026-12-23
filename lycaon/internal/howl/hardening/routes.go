package hardening

// RouteID identifies one route that executes agent SQL on a managed SQLite connection.
type RouteID string

const (
	RouteSQLite3   RouteID = "sqlite3"
	RoutePython    RouteID = "python"
	RouteSavedView RouteID = "saved_view"
	RouteWait      RouteID = "wait"
	RouteSubscribe RouteID = "subscribe"
)

// RouteSpec declares one route in the authoritative agent SQL route catalog.
// Active is true only for routes implemented and live at this revision.
type RouteSpec struct {
	ID         RouteID
	Active     bool
	Dependency string
}

// routeCatalog is the single authoritative list of agent SQL routes.
// At this revision sqlite3, python, and saved_view are active; wait and
// subscribe are added when query subscriptions land.
var routeCatalog = []RouteSpec{
	{ID: RouteSQLite3, Active: true},
	{ID: RoutePython, Active: true},
	{ID: RouteSavedView, Active: true},
	{ID: RouteWait, Active: false, Dependency: "query subscriptions"},
	{ID: RouteSubscribe, Active: false, Dependency: "query subscriptions"},
}
