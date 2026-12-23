package projectsource

import (
	"crypto/sha256"
	"encoding/hex"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Release watcher suppression only when the failed effect left its input intact.
// Partial or uninspectable publication retains its journal scope for recovery.
func sourceFailureLeavesInput(plan *sourceMutationPlan) bool {
	if !plan.Changed {
		return true
	}
	if !plan.EffectStarted && plan.Kind != sourcePlanWrite && plan.Kind != sourcePlanBatchWrite {
		return true
	}
	switch plan.Kind {
	case sourcePlanWrite:
		file, err := os.Open(plan.AbsPath)
		if err != nil {
			return false
		}
		defer func() { _ = file.Close() }()
		digest := sha256.New()
		n, err := io.Copy(digest, io.LimitReader(file, sourceblob.MaxRevisionContentBytes+1))
		return err == nil && n <= sourceblob.MaxRevisionContentBytes && hex.EncodeToString(digest.Sum(nil)) == plan.BaseSHA256
	case sourcePlanBatchWrite:
		for i := range plan.Writes {
			if !sourceFailureLeavesInput(&plan.Writes[i]) {
				return false
			}
		}
		return true
	case sourcePlanCreate, sourcePlanRestore:
		_, err := os.Lstat(plan.AbsPath)
		return os.IsNotExist(err)
	case sourcePlanCopy:
		_, err := os.Lstat(plan.ToAbs)
		return os.IsNotExist(err)
	case sourcePlanRename:
		if plan.HoldStarted {
			return false
		}
		identity, err := fspath.EntryIdentity(plan.FromAbs)
		if err != nil || !fspath.SameEntryAcrossRestart(plan.EntryIdentity, identity) {
			return false
		}
		_, err = os.Lstat(plan.ToAbs)
		return os.IsNotExist(err)
	case sourcePlanMode:
		mode, err := sourceFileMode(plan.AbsPath)
		return err == nil && mode == plan.Mode.From
	case sourcePlanDelete:
		// The deletion may already have removed its input.
		return false
	}
	return false
}
