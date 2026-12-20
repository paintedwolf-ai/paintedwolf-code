package policyfacts

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Limit the published labels to the same scale as the 16 source delivery tags.
const maxPythonReferencePlaces = 16

type pythonPublication struct {
	places  []map[string]any
	display string
	total   int
}

func (p pythonPublication) observe(gc *oar.GuardContext) {
	gc.PutRejectData(toolrejection.SecretReferenceNotResolvedCode, map[string]any{"secret_unresolved_places": p.places, "secret_unresolved_places_total": p.total, "secret_unresolved_places_omitted": p.total - len(p.places)})
	gc.ObservationData["secret_unresolved_places_display"] = p.display
}

// projectPythonReferencePlaces emits one structured count per stream or path,
// plus the separately quoted text for the advisory.
func projectPythonReferencePlaces(observations []guidance.PythonReferencePlaces) ([]map[string]any, string, int) {
	type filePlace struct {
		path string
		id   [32]byte
	}
	streams, files := map[string]int{}, map[filePlace]int{}
	for _, obs := range observations {
		for _, place := range obs.Places {
			if place.Kind == pythonruntime.ReferencePlaceFile {
				files[filePlace{place.Path, place.PathID}] += place.Count
			} else {
				streams[place.Kind] += place.Count
			}
		}
	}
	var records []map[string]any
	var labels []string
	for _, kind := range pythonruntime.ReferencePlaceStreams() {
		if count := streams[kind]; count > 0 {
			records = append(records, map[string]any{"kind": kind, "count": count})
			labels = append(labels, fmt.Sprintf("%s (%d)", kind, count))
		}
	}
	total := len(records) + len(files)
	paths := slices.Collect(maps.Keys(files))
	slices.SortFunc(paths, func(a, b filePlace) int {
		if c := cmp.Compare(a.path, b.path); c != 0 {
			return c
		}
		return slices.Compare(a.id[:], b.id[:])
	})
	for _, place := range paths {
		if len(records) == maxPythonReferencePlaces {
			break
		}
		count := files[place]
		path := boundPythonPlacePath(place.path)
		records = append(records, map[string]any{"kind": "file", "path": path, "count": count})
		labels = append(labels, fmt.Sprintf("%s (%d)", strconv.Quote(path), count))
	}
	display := strings.Join(labels, ", ")
	if omitted := total - len(records); omitted > 0 {
		display += fmt.Sprintf(" (%d places total, %d omitted)", total, omitted)
	}
	return records, display, total
}

// Fit each displayed path in 96 UTF-8 bytes, including its truncation marker.
// Quoting can expand a control byte to four bytes, bounding the rendered label too.
func boundPythonPlacePath(path string) string {
	const limit = 96
	if len(path) <= limit {
		return path
	}
	return runeclamp.ClampBytes(path, limit-len(runeclamp.Marker))
}
