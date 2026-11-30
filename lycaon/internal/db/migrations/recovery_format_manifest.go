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
		Watches(), WorktreeInventory(), WorktreeChatUsage(), HomeStarts(), CommandCompletions(), CompletionCues(), ScratchNames(),
	}
	return map[Baseline]Step{
		current: composeStep(Step{
			ID: "sealed-recovery-storage", Checksum: "8e2729a84d8c2854b55a89011a63c9329daae37e6015f3d75a8076104178b58d",
			From: current, To: target,
		}, seal),
		unsealed: composeStep(Step{
			ID: "compose-and-seal-rc-recovery", Checksum: "96fef4e1b1cfe26f51686a29f6dc75903fa5d62c91f2ba4c151c15e24c2c410d",
			From: unsealed, To: target,
		}, append(milestone, seal)...),
		sealed: composeStep(Step{
			ID: "compose-sealed-rc-recovery", Checksum: "5335497c675f72dee0a83c8cf742a4d09832e0309fd3bd7b5a0f89b540e3afeb",
			From: sealed, To: target,
		}, milestone...),
		priorMilestone: composeStep(Step{
			ID: "seal-milestone-recovery", Checksum: "43eadb364fa9ce1d43c86d8f67c0636e79f2f931a7cd52bb04533622ac10f1d3",
			From: priorMilestone, To: target,
		}, ScratchNames(), seal),
	}
}
