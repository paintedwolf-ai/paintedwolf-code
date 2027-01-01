package mutation

import (
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

// reviewRuledOperands settles the path rules for all operands before the first
// of them changes. A single operand is settled in its own step.
func (inv *invocation) reviewRuledOperands(op api.SourceChangeOp, operands []string, whole bool, target func(source string) (string, bool)) error {
	if len(operands) < 2 {
		return nil
	}
	return inv.reviewRuledSteps(op, operands, whole, target)
}

// reviewRuledSteps is reviewRuledOperands for a command that changes more than
// one file for a single operand.
func (inv *invocation) reviewRuledSteps(op api.SourceChangeOp, operands []string, whole bool, target func(source string) (string, bool)) error {
	if len(inv.tc.Files.PathRules) == 0 {
		return nil
	}
	changes := make([]native.RuledChange, 0, len(operands))
	for _, operand := range operands {
		bound, err := inv.paths.Bind(inv.ctx, operand, op != api.SourceChangeOpCreate)
		if err != nil || bound.Null {
			continue // The step for this operand reports it.
		}
		to, changed := target(bound.Resolved.Abs)
		if changed {
			changes = append(changes, native.RuledChange{Op: op, From: bound.Resolved, To: to, Whole: whole})
		}
	}
	tc, err := native.ReviewRuledChanges(inv.ctx, inv.tc, inv.owners.Revisions.Memory, changes)
	inv.tc = tc
	return err
}

// inPlace is the target of an operand that is changed where it lies, or that
// goes away.
func inPlace(string) (string, bool) { return "", true }

// into gives the place of each source in the destination, and false where
// noClobber leaves the source alone.
func (d transferDestination) into(noClobber bool) func(string) (string, bool) {
	return func(source string) (string, bool) {
		to := d.entry(source)
		if noClobber {
			if _, err := os.Lstat(to); err == nil {
				return "", false
			}
		}
		return to, true
	}
}

// entry is where source will lie.
func (d transferDestination) entry(source string) string {
	if d.directory {
		return filepath.Join(d.abs, filepath.Base(source))
	}
	return d.abs
}
