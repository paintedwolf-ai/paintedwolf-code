package oar

// PythonOutsideReadRoute identifies the recovery route offered when Portable
// Python refuses a path outside its mounted folders.
type PythonOutsideReadRoute string

const (
	PythonOutsideReadRouteCommand PythonOutsideReadRoute = "command"
	PythonOutsideReadRouteRead    PythonOutsideReadRoute = "read"
	PythonOutsideReadRouteAttach  PythonOutsideReadRoute = "attach"
)

// AllPythonOutsideReadRoutes returns the closed set of declared recovery routes.
func AllPythonOutsideReadRoutes() []PythonOutsideReadRoute {
	return []PythonOutsideReadRoute{
		PythonOutsideReadRouteCommand,
		PythonOutsideReadRouteRead,
		PythonOutsideReadRouteAttach,
	}
}

// Valid reports whether r is a declared Python outside-read recovery route.
func (r PythonOutsideReadRoute) Valid() bool {
	switch r {
	case PythonOutsideReadRouteCommand, PythonOutsideReadRouteRead, PythonOutsideReadRouteAttach:
		return true
	default:
		return false
	}
}
