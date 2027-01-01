package oar

import "slices"

// PythonOutsideReadRoute identifies the recovery route offered when Portable
// Python refuses a path outside its mounted folders.
type PythonOutsideReadRoute string

const (
	PythonOutsideReadRouteCommand PythonOutsideReadRoute = "command"
	PythonOutsideReadRouteAttach  PythonOutsideReadRoute = "attach"
)

var pythonOutsideReadRoutes = [...]PythonOutsideReadRoute{
	PythonOutsideReadRouteCommand,
	PythonOutsideReadRouteAttach,
}

// Valid reports whether r is a declared Python outside-read recovery route.
func (r PythonOutsideReadRoute) Valid() bool {
	return slices.Contains(pythonOutsideReadRoutes[:], r)
}
