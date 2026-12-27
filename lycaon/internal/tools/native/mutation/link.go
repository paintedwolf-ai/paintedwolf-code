package mutation

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/tools/native"
)

func runLn(inv *invocation) error {
	operands := inv.operands()
	if len(operands) != 2 {
		return inv.usage(inv.name(), "TARGET LINK")
	}
	if !inv.flag("-s") && !inv.flag("-r") {
		return inv.unsupportedForm("ln", "hard links are unavailable; use ln -s or cp")
	}
	target, link := operands[0], operands[1]
	bound, err := inv.bindStructured(link)
	if err != nil {
		return selectionError(link, err)
	}
	to := bound.Resolved.Abs
	info, found, err := bound.Lookup(!inv.flag("-n"))
	if err != nil {
		return selectionError(link, err)
	}
	if found && info.Mode.IsDir() {
		to = filepath.Join(to, filepath.Base(target))
	}
	if err := inv.owners.Revisions.SaveDrafts(inv.ctx, inv.tc, to, false); err != nil {
		return err
	}
	if inv.flag("-r") {
		source, err := inv.bind(target, false)
		if err != nil {
			return err
		}
		target, err = filepath.Rel(filepath.Dir(to), source.Resolved.Abs)
		if err != nil {
			return inv.usage(operands[0], "a target on the same volume as the link")
		}
	}
	pin, err := inv.owners.Revisions.CaptureDestination(inv.ctx, inv.tc, to)
	if err != nil {
		return err
	}
	if err := inv.recordPin(pin); err != nil {
		return err
	}
	if err := inv.owners.Operations.Write.Link(inv.ctx, native.LinkInput{Path: to, Target: target, Force: inv.flag("-f"), Destination: pin, Memory: inv.owners.Revisions.Memory}, inv.tc); err != nil {
		if reason, ok := ordinary(err); ok {
			inv.fail(link, reason)
			return nil
		}
		return err
	}
	inv.effects++
	inv.verbose("%s -> %s", quote(link), quote(target))
	return nil
}
