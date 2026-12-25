package exec

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/workcount"
)

// ReaperCommand is the argument that runs the engine binary as the companion
// started by StartReaper.
const ReaperCommand = "internal-process-reaper"

// Reaper protocol lines are "<op><kind><payload>\n": op '+' tracks and '-'
// forgets; kind 'g' names a process group/session leader, 's' a command
// supervisor, 'p' a single process, 'm' a surviving session member transferred
// before leader reap, 'd' a directory by absolute path, and 'b' the engine's
// sandbox mark directory.
const (
	reaperGroup      byte = 'g'
	reaperSupervisor byte = 's'
	reaperProcess    byte = 'p'
	reaperMember     byte = 'm'
	reaperDir        byte = 'd'
	reaperMark       byte = 'b'
)

// TrackProcess records a started child that shares the engine's process group,
// so that one process cannot outlive the engine. The returned func forgets it
// once the child has exited.
func TrackProcess(pid int) (untrack func()) { return trackPID(reaperProcess, pid) }

// TrackScratchDir records a scratch directory the engine owns, so the reaper
// removes it if the engine exits first. The returned func removes the
// directory and forgets it; a failed removal stays with the reaper.
func TrackScratchDir(path string) (remove func()) {
	untrack := func() {}
	if reaperDirPath(path) {
		untrack = track(reaperDir, path)
	}
	return func() {
		if os.RemoveAll(path) == nil { // #nosec G703 -- a run directory the caller created with os.MkdirTemp
			untrack()
		}
	}
}

// RemoveEndedWork removes the action directories and sandbox marks of earlier
// boots and returns how many. The reaper keeps them while a process it could not
// identify may still use them, and never sees those of a power loss. Two kernels
// that share a state folder take each other's work for ended.
func RemoveEndedWork() (int, error) {
	root, err := configdir.Root()
	if err != nil {
		return 0, err
	}
	dirs, err := osprocess.EndedBootDirs(enginepaths.ActionWorkRootUnder(root), enginepaths.ActionWorkPrefix)
	marks, markErr := osprocess.EndedBootDirs(filepath.Join(root, sandboxmark.DirectoryName), "")
	errs := []error{err, markErr}
	for _, dir := range append(dirs, marks...) {
		errs = append(errs, os.RemoveAll(dir))
	}
	return len(dirs) + len(marks), errors.Join(errs...)
}

func trackPID(kind byte, id int) func() {
	if id <= 0 {
		return func() {}
	}
	inc, ok := osprocess.IncarnationOf(id)
	if !ok {
		inc = osprocess.Incarnation{PID: id}
	}
	return trackIncarnation(kind, inc)
}

// processLaunches counts each child registered with the reaper; every launch
// registers its process or group as it starts.
var processLaunches = workcount.For("process")

// programLaunches counts launched programs by executable base name.
var programLaunches = workcount.For("process_launches_by_program")

// kindLaunches counts prepared launches by their plan's launch kind.
var kindLaunches = workcount.For("process_launches_by_kind")

func countProgramLaunch(path string) { programLaunches.Inc(filepath.Base(path)) }

// countLaunch attributes a started command: a prepared command runs its
// recorded executable through the launch helper, so the helper path names
// nothing about it.
func countLaunch(cmd *exec.Cmd) {
	if value, ok := preparedLifecycles.Load(cmd); ok {
		state := value.(*preparedLifecycle)
		kindLaunches.Inc(string(state.kind))
		countProgramLaunch(state.executablePath)
		return
	}
	countProgramLaunch(launchTarget(cmd))
}

func trackIncarnation(kind byte, inc osprocess.Incarnation) func() {
	if inc.PID <= 0 {
		return func() {}
	}
	processLaunches.Inc("launches")
	addPayload := strconv.Itoa(inc.PID)
	if inc.Start > 0 {
		addPayload = fmt.Sprintf("%d:%d", inc.PID, inc.Start)
	}
	return trackWithRemovePayload(kind, addPayload, strconv.Itoa(inc.PID))
}

func trackReaperMembers(leaderPID int, members []osprocess.Incarnation) {
	if leaderPID <= 0 {
		return
	}
	for _, member := range members {
		if member.PID > 0 && member.Start > 0 {
			_ = sendReaper('+', reaperMember, fmt.Sprintf("%d:%d:%d", leaderPID, member.PID, member.Start))
		}
	}
}

// The reaper accepts temp descendants and individual host-owned action directories.
func reaperDirPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\n\r") {
		return false
	}
	if root, err := configdir.Root(); err == nil && filepath.Dir(path) == enginepaths.ActionWorkRootUnder(root) && strings.HasPrefix(filepath.Base(path), enginepaths.ActionWorkPrefix) {
		return true
	}
	rel, err := filepath.Rel(filepath.Clean(os.TempDir()), path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
