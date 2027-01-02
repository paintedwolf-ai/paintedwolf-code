package hitl

import (
	"fmt"
	"strings"
)

// LaunchChangeKind names one way in which an allowed call came to reach more.
type LaunchChangeKind string

const (
	LaunchReads         LaunchChangeKind = "reads"
	LaunchWrites        LaunchChangeKind = "writes"
	LaunchReaches       LaunchChangeKind = "reaches"
	LaunchWritesProject LaunchChangeKind = "writes_project"
	LaunchNetwork       LaunchChangeKind = "network"
	LaunchOther         LaunchChangeKind = "other"
)

// LaunchChange is one thing that a call can reach and that nobody has
// answered for.
type LaunchChange struct {
	Kind LaunchChangeKind
	Path string
}

// launchChangesShown bounds the changes that a card names one by one.
const launchChangesShown = 4

// LaunchChangeText says on a card what changed after the call was allowed.
func LaunchChangeText(changes []LaunchChange) string {
	if len(changes) == 0 {
		return ""
	}
	parts := make([]string, 0, launchChangesShown+1)
	for i, change := range changes {
		if i == launchChangesShown {
			parts = append(parts, fmt.Sprintf(LaunchChangesMore, len(changes)-i))
			break
		}
		switch change.Kind {
		case LaunchReads:
			parts = append(parts, fmt.Sprintf(LaunchChangeReads, change.Path))
		case LaunchWrites:
			parts = append(parts, fmt.Sprintf(LaunchChangeWrites, change.Path))
		case LaunchReaches:
			parts = append(parts, fmt.Sprintf(LaunchChangeReaches, change.Path))
		case LaunchWritesProject:
			parts = append(parts, LaunchChangeWritesProject)
		case LaunchNetwork:
			parts = append(parts, LaunchChangeNetwork)
		default:
			parts = append(parts, LaunchChangeOther)
		}
	}
	return fmt.Sprintf(LaunchChanged, strings.Join(parts, "; "))
}
