package surface

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
)

// SurfaceExit returns a surface's declared exit class.
func SurfaceExit(surfaceID string) (surfacecatalog.ExitClass, error) {
	exits, err := AllSurfaceExits()
	if err != nil {
		return "", err
	}
	c, ok := exits[strings.TrimSpace(surfaceID)]
	if !ok {
		return "", fmt.Errorf("unknown coordinator surface %q", surfaceID)
	}
	return c, nil
}

// AllSurfaceExits returns every surface's declared exit class.
func AllSurfaceExits() (map[string]surfacecatalog.ExitClass, error) {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return nil, err
	}
	ids := catalog.SurfaceIDs()
	out := make(map[string]surfacecatalog.ExitClass, len(ids))
	for _, id := range ids {
		row, rowErr := catalog.Surface(id)
		if rowErr != nil {
			return nil, rowErr
		}
		out[id] = row.Exit
	}
	return out, nil
}

// PublishesMidTurnText reports whether text accompanying tool calls on a surface
// is speech. An unknown surface, such as a root editor session's, is private.
func PublishesMidTurnText(surfaceID string) bool {
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return false
	}
	row, err := catalog.Surface(strings.TrimSpace(surfaceID))
	return err == nil && row.PublishesMidTurnText
}

// SurfaceDeliversReport reports whether a surface delivers a report.
func SurfaceDeliversReport(surfaceID string) bool {
	c, err := SurfaceExit(surfaceID)
	return err == nil && c == surfacecatalog.ExitReport
}
