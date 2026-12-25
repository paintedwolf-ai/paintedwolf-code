//go:build unix

package exec

import (
	"bufio"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
)

type reaperOps struct {
	sessionOps
	markedProcesses  func(sandboxmark.Launch) ([]osprocess.Incarnation, error)
	signalSupervisor func(osprocess.Incarnation, bool) bool
	// supervises reports that a recorded process is a command supervisor.
	supervises func(osprocess.Incarnation) (bool, error)
	// everyoneListed says why a listing could leave out a process.
	everyoneListed func() error
	drainLimit     time.Duration
}

func defaultReaperOps() reaperOps {
	platform := platformOps()
	return reaperOps{
		sessionOps:       platform.sessionOps,
		markedProcesses:  sandboxmark.Processes,
		signalSupervisor: platform.signalSupervisor,
		supervises:       runsSupervisor,
		everyoneListed:   osprocess.EveryoneListed,
		drainLimit:       reaperDrainTimeout,
	}
}

type reaperKey struct {
	kind byte
	inc  osprocess.Incarnation
	path string
}

type reaperEntry struct {
	kind    byte
	leader  osprocess.Incarnation
	members []osprocess.Incarnation
	path    string
	count   int
}

// readReaperEntriesWithOps replays the engine's registrations until in closes
// and returns what is still tracked. Entries are keyed by full incarnation so a
// reused PID stands beside an earlier one without replacing it or its living
// members.
func readReaperEntriesWithOps(in io.Reader, ops reaperOps) map[reaperKey]*reaperEntry {
	entries := map[reaperKey]*reaperEntry{}
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 3 {
			continue
		}
		op, kind, payload := line[0], line[1], line[2:]
		if op == '+' && kind == reaperMember {
			recordReaperMember(entries, payload)
			continue
		}
		switch op {
		case '+':
			key, entry := parseReaperEntry(kind, payload, ops)
			if entry == nil {
				continue
			}
			if prior := entries[key]; prior != nil {
				entry = prior
			}
			entries[key] = entry
			entry.count++
		case '-':
			key, ok := reaperEntryKey(kind, payload)
			if !ok {
				continue
			}
			if entry := entries[key]; entry != nil {
				entry.count--
				if entry.count <= 0 {
					entry.members = slices.DeleteFunc(entry.members, func(inc osprocess.Incarnation) bool { return !ops.phase(inc).MayRun() })
					if len(entry.members) == 0 {
						delete(entries, key)
					} else {
						entry.count = 0
					}
				}
			}
		}
	}
	return entries
}

func recordReaperMember(entries map[reaperKey]*reaperEntry, payload string) {
	parts := strings.Split(payload, ":")
	if len(parts) != 4 {
		return
	}
	leaderID, err1 := strconv.Atoi(parts[0])
	leaderStart, err2 := strconv.ParseInt(parts[1], 10, 64)
	memberID, err3 := strconv.Atoi(parts[2])
	memberStart, err4 := strconv.ParseInt(parts[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || leaderID <= 0 || leaderStart < 0 || memberID <= 0 || memberStart <= 0 {
		return
	}
	leader := osprocess.Incarnation{PID: leaderID, Start: leaderStart}
	key := reaperKey{kind: reaperGroup, inc: leader}
	entry := entries[key]
	if entry == nil {
		entry = &reaperEntry{
			kind:   reaperGroup,
			leader: leader,
		}
		entries[key] = entry
	}
	entry.members = appendIncarnation(entry.members, osprocess.Incarnation{PID: memberID, Start: memberStart})
}

func parseReaperIncarnation(payload string) (osprocess.Incarnation, bool, bool) {
	idText, startText, hasStart := strings.Cut(payload, ":")
	id, err := strconv.Atoi(idText)
	if err != nil || id <= 0 {
		return osprocess.Incarnation{}, false, false
	}
	if !hasStart {
		return osprocess.Incarnation{PID: id}, false, true
	}
	start, startErr := strconv.ParseInt(startText, 10, 64)
	if startErr != nil || start <= 0 {
		return osprocess.Incarnation{}, false, false
	}
	return osprocess.Incarnation{PID: id, Start: start}, true, true
}

func reaperEntryKey(kind byte, payload string) (reaperKey, bool) {
	if kind == reaperDir || kind == reaperMark {
		return reaperKey{kind: kind, path: payload}, true
	}
	inc, _, ok := parseReaperIncarnation(payload)
	if !ok {
		return reaperKey{}, false
	}
	return reaperKey{kind: kind, inc: inc}, true
}

func parseReaperEntry(kind byte, payload string, ops reaperOps) (reaperKey, *reaperEntry) {
	switch kind {
	case reaperDir:
		if !reaperDirPath(payload) {
			return reaperKey{}, nil
		}
		return reaperKey{kind: kind, path: payload}, &reaperEntry{kind: kind, path: payload}
	case reaperMark:
		if !filepath.IsAbs(payload) || filepath.Clean(payload) != payload {
			return reaperKey{}, nil
		}
		return reaperKey{kind: kind, path: payload}, &reaperEntry{kind: kind, path: payload}
	case reaperGroup, reaperProcess, reaperSupervisor:
		wireInc, hasStart, ok := parseReaperIncarnation(payload)
		if !ok {
			return reaperKey{}, nil
		}
		leader := wireInc
		if !hasStart && ops.incarnationOf != nil {
			if resolved, known := ops.incarnationOf(wireInc.PID); known {
				leader = resolved
			}
		}
		return reaperKey{kind: kind, inc: wireInc}, &reaperEntry{kind: kind, leader: leader}
	}
	return reaperKey{}, nil
}
