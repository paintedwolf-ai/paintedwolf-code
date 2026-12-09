// Package watchkind holds the host properties of wait and watch condition
// kinds and of worker watch events. The condition table is generated from the
// x-paintedwolf-condition-kinds maps in the wait and watch tool schemas; every
// consumer reads it here.
package watchkind

import (
	"slices"
	"strings"
)

// Kind is one condition kind's declared properties.
type Kind struct {
	// Wait and Watch report which tool schemas enumerate the kind.
	Wait  bool
	Watch bool
	// Arguments are the condition fields the kind accepts besides kind.
	Arguments []string
	// Standing kinds may be owned by a person as standing watches.
	Standing bool
	// SourceBacked kinds match a project root's files or Git refs.
	SourceBacked bool
	// Scheduled kinds fire on the clock.
	Scheduled bool
	// OneShot kinds end their watch on any match; OneShotWith names the
	// argument that makes a match final when it is set.
	OneShot     bool
	OneShotWith string
	// CoordinatorSnapshot kinds take initial matches from the chat's worker
	// and scan state.
	CoordinatorSnapshot bool
	// WorkerDecision kinds match a worker's open decision.
	WorkerDecision bool
}

// Lookup returns the declared properties of kind. An undeclared kind reports
// false and has no properties.
func Lookup(kind string) (Kind, bool) {
	k, ok := kinds[strings.TrimSpace(kind)]
	return k, ok
}

// Accepts reports whether kind accepts the named condition argument.
func Accepts(kind, argument string) bool {
	k, ok := Lookup(kind)
	return ok && slices.Contains(k.Arguments, argument)
}

// Names returns every declared kind, sorted.
func Names() []string {
	out := make([]string, 0, len(kinds))
	for name := range kinds {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// WaitKinds returns the kinds the wait schema enumerates, sorted.
func WaitKinds() []string { return selectKinds(func(k Kind) bool { return k.Wait }) }

// WatchKinds returns the kinds the watch schema enumerates, sorted.
func WatchKinds() []string { return selectKinds(func(k Kind) bool { return k.Watch }) }

func selectKinds(keep func(Kind) bool) []string {
	var out []string
	for _, name := range Names() {
		if keep(kinds[name]) {
			out = append(out, name)
		}
	}
	return out
}

// Is reports whether kind is declared and has the property has selects.
func Is(kind string, has func(Kind) bool) bool {
	k, ok := Lookup(kind)
	return ok && has(k)
}

// IsStanding reports whether a person may own kind as a standing watch.
func IsStanding(k Kind) bool { return k.Standing }

// IsSourceBacked reports whether kind matches project source.
func IsSourceBacked(k Kind) bool { return k.SourceBacked }

// IsScheduled reports whether kind fires on the clock.
func IsScheduled(k Kind) bool { return k.Scheduled }

// NeedsCoordinatorSnapshot reports whether kind takes initial matches from
// the chat's worker and scan state.
func NeedsCoordinatorSnapshot(k Kind) bool { return k.CoordinatorSnapshot }

// MatchesWorkerDecision reports whether a worker's open decision matches kind.
func MatchesWorkerDecision(k Kind) bool { return k.WorkerDecision }
