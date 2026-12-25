package pythonruntime

import (
	"context"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

const (
	wasiLookupSymlinkFollow uint32 = 1 << 0

	wasiFstFlagAtim    uint32 = 1 << 0
	wasiFstFlagAtimNow uint32 = 1 << 1
	wasiFstFlagMtim    uint32 = 1 << 2
	wasiFstFlagMtimNow uint32 = 1 << 3
	wasiFstFlagMask    uint32 = wasiFstFlagAtim | wasiFstFlagAtimNow | wasiFstFlagMtim | wasiFstFlagMtimNow
)

type wasiTimeCallKey struct{}

// wasiTimeCallState holds invocation-local WASI timestamp import metadata
// captured by the reference runtime's function listener. Each Execute call
// binds its own pointer into execCtx so concurrent modules never interfere.
type wasiTimeCallState struct {
	inPathSetTimes bool
	inFdSetTimes   bool
	lookupFlags    uint32
	fstFlags       uint32
}

func wasiTimeStateFromContext(ctx context.Context) *wasiTimeCallState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(wasiTimeCallKey{}).(*wasiTimeCallState)
	return st
}

func validateWASILookupFlags(flags uint32) bool {
	return flags&^wasiLookupSymlinkFollow == 0
}

func validateWASIFstFlags(fstFlags uint32) bool {
	if fstFlags&^wasiFstFlagMask != 0 {
		return false
	}
	if fstFlags&(wasiFstFlagAtim|wasiFstFlagAtimNow) == (wasiFstFlagAtim | wasiFstFlagAtimNow) {
		return false
	}
	if fstFlags&(wasiFstFlagMtim|wasiFstFlagMtimNow) == (wasiFstFlagMtim | wasiFstFlagMtimNow) {
		return false
	}
	return true
}

func resolveWASITimesChecked(clk Clock, atim, mtim int64, fstFlags uint32) (int64, int64, bool) {
	if !validateWASIFstFlags(fstFlags) {
		return 0, 0, false
	}
	var now int64
	if fstFlags&(wasiFstFlagAtimNow|wasiFstFlagMtimNow) != 0 {
		if clk != nil {
			now = clk.Now().UnixNano()
		}
	}
	outA := experimentalsys.UTIME_OMIT
	outM := experimentalsys.UTIME_OMIT
	if fstFlags&wasiFstFlagAtim != 0 {
		outA = atim
	} else if fstFlags&wasiFstFlagAtimNow != 0 {
		outA = now
	}
	if fstFlags&wasiFstFlagMtim != 0 {
		outM = mtim
	} else if fstFlags&wasiFstFlagMtimNow != 0 {
		outM = now
	}
	return outA, outM, true
}

type utimensFollowFS interface {
	UtimensWithFollow(p string, atim, mtim int64, follow bool) experimentalsys.Errno
}
