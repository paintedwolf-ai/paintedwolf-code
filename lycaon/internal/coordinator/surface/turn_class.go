package surface

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
)

// TurnClass returns the turn class a coordinator surface declares. A surface
// outside the catalog, such as a worker or editor turn, declares none.
func TurnClass(surfaceID string) turnclass.Class {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return ""
	}
	row, err := catalog.Surface(strings.TrimSpace(surfaceID))
	if err != nil {
		return ""
	}
	return row.TurnClass
}
