package migrations

import (
	"crypto/sha256"
	"fmt"
)

// WithRecoveryFormat admits the exact RC and milestone shapes. Every accepted
// route reaches the sealed physical schema before a writer can open the store.
func (r *Registry) WithRecoveryFormat(target Baseline) (*Registry, error) {
	if r.current != ComposedRecoveryFormatSource() || target != (Baseline{Revision: 5, Shape: recoveryFormatTargetShape}) {
		return nil, fmt.Errorf("unrecognized recovery storage format route")
	}
	steps := recoveryFormatSteps(r.current, target)
	for _, step := range steps {
		if fmt.Sprintf("%x", sha256.Sum256(step.Source)) != step.Checksum {
			return nil, fmt.Errorf("migration %q source differs from its recorded checksum", step.ID)
		}
	}
	out := *r
	out.current = target
	out.formatSteps = steps
	return &out, nil
}

func recoveryFormatSteps(current, target Baseline) map[Baseline]Step {
	unsealed := RecoveryFormatSource()
	sealed := Baseline{Revision: 5, Shape: "264f7c5506b3cba98950ab66893b7df1c6abe4c476577d7bd12c3b40ea01d316"}
	priorMilestone := Baseline{Revision: 5, Shape: "7e46fe7aec6166d625259a5b5e0de4528203dd725c494902878a9621452803d6"}
	seal := formatSQL(recoveryFormatSQL, recoveryStorageWriteBytes)
	milestone := []Part{
		frozenRCProgressRows(), frozenRCWindowCoverage(), formatSQL(recoveryFormatAskLatchSQL, recoveryStorageWriteBytes),
		Watches(), WorktreeInventory(), WorktreeChatUsage(), HomeStarts(), CommandCompletions(), CompletionCues(), ScratchNames(), CheckpointFamilyScopes(),
	}
	return map[Baseline]Step{
		current: composeStep(Step{
			ID: "sealed-recovery-storage", Checksum: "8e2729a84d8c2854b55a89011a63c9329daae37e6015f3d75a8076104178b58d",
			From: current, To: target,
		}, seal),
		unsealed: composeStep(Step{
			ID: "compose-and-seal-rc-recovery", Checksum: "8f87d9fc4d9cb495b31d44d49d7daa6c57a4ee484cd43f96ee3643ded1aee91c",
			From: unsealed, To: target,
		}, append(milestone, seal)...),
		sealed: composeStep(Step{
			ID: "compose-sealed-rc-recovery", Checksum: "91aff7a79459bfa635616a8ad31584cba6a0d3127bf178cf28195f8c83714d31",
			From: sealed, To: target,
		}, milestone...),
		priorMilestone: composeStep(Step{
			ID: "seal-milestone-recovery", Checksum: "2b5b0acbb611ef3fa197938150fd312efc4c106fdf71e4f586090ed101c6d2ae",
			From: priorMilestone, To: target,
		}, ScratchNames(), CheckpointFamilyScopes(), seal),
	}
}
