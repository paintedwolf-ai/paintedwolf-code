package oar

import "slices"

// PythonOutsideReadRoute identifies the recovery route offered when Portable
// Python refuses a path outside its mounted folders.
type PythonOutsideReadRoute string

const (
	PythonOutsideReadRouteCommand PythonOutsideReadRoute = "command"
	PythonOutsideReadRouteRead    PythonOutsideReadRoute = "read"
	PythonOutsideReadRouteAttach  PythonOutsideReadRoute = "attach"
)

var pythonOutsideReadRoutes = [...]PythonOutsideReadRoute{
	PythonOutsideReadRouteCommand,
	PythonOutsideReadRouteRead,
	PythonOutsideReadRouteAttach,
}

// AllPythonOutsideReadRoutes returns the closed set of declared recovery routes.
func AllPythonOutsideReadRoutes() []PythonOutsideReadRoute {
	return slices.Clone(pythonOutsideReadRoutes[:])
}

// Valid reports whether r is a declared Python outside-read recovery route.
func (r PythonOutsideReadRoute) Valid() bool {
	return slices.Contains(pythonOutsideReadRoutes[:], r)
}
