package recall

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
)

type endpoint struct{ path, rootID string }

// endpoints lists the places a result names, its own first.
func (o observation) endpoints() []endpoint {
	places := []endpoint{{o.path, o.rootID}}
	add := func(path string) {
		roots := o.details.PathRoots[path]
		if len(roots) == 0 {
			roots = []string{o.rootID}
		}
		for _, root := range roots {
			if place := (endpoint{path, root}); !slices.Contains(places, place) {
				places = append(places, place)
			}
		}
	}
	for _, path := range o.details.PathsTouched {
		add(path)
	}
	for _, path := range slices.Sorted(maps.Keys(o.details.PathRoots)) {
		add(path)
	}
	return places
}

// see shows a result at the first of its places this caller sees, and withholds
// its body when another is hidden. It is false when every place is hidden.
func (r relationReader) see(ctx context.Context, facts *statementFacts, o *observation) (bool, error) {
	shown := -1
	places := o.endpoints()
	for i, place := range places {
		visible, err := r.rootVisible(ctx, facts, o.projectID, place.rootID)
		if err != nil {
			return false, err
		}
		if !visible {
			o.withheld = true
		} else if shown < 0 {
			shown = i
		}
	}
	if shown > 0 {
		o.path, o.rootID = places[shown].path, places[shown].rootID
		o.line, o.endLine = 0, 0
	}
	return shown >= 0, nil
}

// rootVisible asks the caller's own folders for its project, and the folders
// another project has attached for that project.
func (r relationReader) rootVisible(ctx context.Context, facts *statementFacts, projectID, rootID string) (bool, error) {
	visible := r.caller.Topology.VisibleRoots
	if rootID == "" || (projectID == r.caller.ProjectID && visible == nil) {
		return true, nil
	}
	if projectID == r.caller.ProjectID {
		return visible[rootID], nil
	}
	attached, known := facts.attached[projectID]
	if !known {
		roots, err := db.New(r.db).ListProjectRoots(ctx, projectID)
		if err != nil {
			return false, fmt.Errorf("read folders of project %s: %w", projectID, err)
		}
		attached = map[string]bool{}
		for _, root := range roots {
			attached[root.ID] = true
		}
		facts.attached[projectID] = attached
	}
	return attached[rootID], nil
}
