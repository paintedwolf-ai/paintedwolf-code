package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
)

// SurfaceFinishesWithUserProse reports a surface the catalog lets close with grounded prose.
func SurfaceFinishesWithUserProse(surfaceID string) bool {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return false
	}
	row, err := catalog.Surface(strings.TrimSpace(surfaceID))
	return err == nil && row.ProseFinish
}
