package osprocess

import (
	"regexp"
	"slices"
)

// Ended are processes that the host ended. Names are those of their programs,
// each once, as far as the kernel told them.
type Ended struct {
	Count int      `json:"count,omitempty"`
	Names []string `json:"names,omitempty"`
}

// A process chooses its own name, and a reader sees these in the host's words.
var plainProgramName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._+-]{0,31}$`)

// Add counts one more process.
func (e *Ended) Add(name string) {
	e.Count++
	if plainProgramName.MatchString(name) && !slices.Contains(e.Names, name) {
		e.Names = append(slices.Clip(e.Names), name)
	}
}

// Merge adds the processes of other.
func (e Ended) Merge(other Ended) Ended {
	merged := Ended{Count: e.Count + other.Count, Names: slices.Clone(e.Names)}
	for _, name := range other.Names {
		if !slices.Contains(merged.Names, name) {
			merged.Names = append(merged.Names, name)
		}
	}
	return merged
}

// LeftBehind are those of the members below primary that nobody waits for any
// more: the process that started them has ended, as a service's starter does.
func LeftBehind(primary int, members []Incarnation) (Ended, map[Incarnation]bool) {
	parents := map[int]bool{primary: true}
	for _, inc := range members {
		if inc.Phase().MayRun() {
			parents[inc.PID] = true
		}
	}
	var left Ended
	which := map[Incarnation]bool{}
	for _, inc := range members {
		parent, known := ParentPID(inc.PID)
		if inc.PID == primary || !known || parents[parent] || !inc.Phase().MayRun() {
			continue
		}
		name, _ := CommandName(inc.PID)
		left.Add(name)
		which[inc] = true
	}
	return left, which
}
