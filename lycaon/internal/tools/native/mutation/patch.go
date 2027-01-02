package mutation

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/patchapply"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
)

// patchSection is one file section bound to its targets and computed result.
type patchSection struct {
	file    patchapply.File
	display string
	target  PatchTarget
	text    patchapply.Text
	change  PatchResult
	// from is the earlier section whose result this one continues.
	from *patchSection
	// skipped holds GNU's reason the whole section was ignored.
	skipped string
	// reversed is GNU's notice that the section is applied the other way round.
	reversed string
	// keepReason is set when a deletion left content behind.
	keepReason string
	// unmatched is set when a hunk found no place in the file.
	unmatched *sourceview.Unmatched
	effect    PatchEffect
}

// patchRun is one patch command: its files, the folder and names they are found by, and the
// sections of its input.
type patchRun struct {
	*invocation
	dir      string
	operands []string
	strip    int
	stripSet bool
	dryRun   bool
	sections []*patchSection
}

// runPatch is GNU patch over the mutation owners: every section is parsed,
// captured and computed before the first file publishes, and each file then
// lands through the pinned write door at its captured revision. It never
// writes .rej or .orig files; failed hunks go to stderr in GNU's wording and
// to the receipt's evidence.
func runPatch(inv *invocation) error {
	p := &patchRun{invocation: inv, operands: inv.operands(), dryRun: inv.flag("--dry-run")}
	var err error
	if p.strip, p.stripSet, err = inv.count("-p"); err != nil {
		return err
	}
	fuzz, fuzzSet, err := inv.count("-F")
	if err != nil {
		return err
	}
	if !fuzzSet {
		fuzz = 2
	}
	if len(p.operands) > 2 {
		return inv.usage(p.operands[2], "at most ORIGFILE and PATCHFILE")
	}
	p.dir, _ = inv.value("-d")
	input, err := p.readInput()
	if err != nil {
		return err
	}
	parsed, err := patchapply.Parse(input)
	if errors.Is(err, patchapply.ErrNoPatch) {
		_, _ = fmt.Fprintln(inv.stderr, "patch: **** Only garbage was found in the patch input.")
		inv.status = 2
		return nil
	}
	if err != nil {
		_, _ = fmt.Fprintf(inv.stderr, "patch: **** malformed patch: %v\n", err)
		inv.status = 2
		return nil
	}
	p.sections = make([]*patchSection, 0, len(parsed.Files))
	for _, file := range parsed.Files {
		if file.IsBinary {
			return inv.unsupportedForm("GIT binary patch", "git apply for Git binary patches")
		}
		if file.Symlink() {
			return inv.unsupportedForm("symbolic link patch", "a regular file patch")
		}
		if inv.flag("-R") {
			if file, err = patchapply.Reverse(file); err != nil {
				return err
			}
		}
		section, err := p.bindSection(file)
		if err != nil {
			return err
		}
		p.sections = append(p.sections, section)
	}
	if !p.dryRun {
		if inv.tc, err = inv.owners.OpenPatch(inv.ctx, inv.tc, p.targets()); err != nil {
			return err
		}
	}
	if err := p.captureSections(); err != nil {
		return err
	}
	failures := []patchapply.Failure{}
	for _, section := range p.sections {
		p.compute(section, patchapply.Options{Fuzz: fuzz})
		failures = append(failures, section.text.Failures(section.display)...)
	}
	if len(failures) > 0 {
		inv.evidence = toolcontract.OperationEvidence{Kind: patchapply.EvidenceKind, EvidenceRef: patchapply.EvidenceRef(failures)}
	}
	if !p.dryRun {
		if err := p.review(); err != nil {
			return err
		}
	}
	p.searchUnmatched()
	for _, section := range p.sections {
		if err := p.publish(section); err != nil {
			return err
		}
	}
	p.reportUnmatched()
	return nil
}

func (p *patchRun) targets() []PatchTarget {
	targets := make([]PatchTarget, 0, len(p.sections))
	for _, section := range p.sections {
		targets = append(targets, section.target)
	}
	return targets
}

// searchUnmatched keeps what is known of each existing file in which a hunk
// found no place, before this patch writes it.
func (p *patchRun) searchUnmatched() {
	for _, section := range p.sections {
		if section.skipped == "" && section.text.Failed > 0 && section.from == nil && section.target.Exists {
			file := sourceview.SearchedText(p.ctx, p.tc, section.target.OldAbs, section.display, section.target.Before, sourceview.Extent{Part: section.text.PartSearched})
			section.unmatched = &file
		}
	}
}

// reportUnmatched reports those files that are still at their paths.
func (p *patchRun) reportUnmatched() {
	wrote, removed := map[string]bool{}, map[string]bool{}
	for _, section := range p.sections {
		if section.effect.Wrote {
			wrote[section.target.NewAbs] = true
		}
		if section.effect.Removed {
			removed[section.target.OldAbs] = true
		}
	}
	var files []sourceview.Unmatched
	for _, section := range p.sections {
		if section.unmatched == nil || removed[section.target.OldAbs] {
			continue
		}
		section.unmatched.Rewritten = wrote[section.target.OldAbs]
		files = append(files, *section.unmatched)
	}
	sourceview.ReportUnmatched(p.tc, files...)
}

// captureSections pins every section's input and destination before anything
// is computed. A later section on a file an earlier one produces continues
// from that result: it takes over the earlier capture and publication.
func (p *patchRun) captureSections() error {
	if !p.dryRun {
		// Every target must be known before even a draft can be saved.
		saved := map[string]bool{"": true}
		for _, section := range p.sections {
			for _, abs := range []string{section.target.OldAbs, section.target.NewAbs} {
				if !saved[abs] {
					if err := p.owners.Revisions.SaveDrafts(p.ctx, p.tc, abs, false); err != nil {
						return err
					}
					saved[abs] = true
				}
			}
		}
	} else {
		if err := AdmitPatchTrial(p.tc, p.targets()); err != nil {
			return err
		}
	}
	produced := map[string]*patchSection{}
	execution := p.request.Invocation.Identity.ExecutionID
	for _, section := range p.sections {
		if earlier, ok := produced[section.target.OldAbs]; ok && section.target.OldAbs != "" {
			section.from = earlier
			section.target = PatchTarget{OldAbs: earlier.target.OldAbs, NewAbs: section.target.NewAbs, Exists: earlier.target.Exists, source: earlier.target.source, destination: earlier.target.destination}
		} else if p.dryRun {
			target, err := p.captureDryRun(execution, section.target.OldAbs, section.target.NewAbs)
			if err != nil && !errors.Is(err, ErrPatchTargetMissing) {
				return err
			}
			section.target = target
		} else {
			target, err := p.owners.CapturePatchTarget(p.ctx, p.tc, execution, section.target.OldAbs, section.target.NewAbs)
			if err != nil && !errors.Is(err, ErrPatchTargetMissing) {
				return err
			}
			section.target = target
		}
		if section.target.NewAbs != "" {
			produced[section.target.NewAbs] = section
		}
	}
	return nil
}

// captureDryRun pins a dry-run section without saving open drafts.
func (p *patchRun) captureDryRun(executionID, oldAbs, newAbs string) (PatchTarget, error) {
	target := PatchTarget{OldAbs: oldAbs, NewAbs: newAbs}
	if oldAbs != "" {
		captured, err := p.owners.Revisions.CaptureBytes(p.ctx, p.tc, oldAbs, p.owners.limit("stream_bytes"))
		if err != nil {
			if _, ok := ordinary(err); ok {
				return target, errors.Join(ErrPatchTargetMissing, err)
			}
			return target, err
		}
		defer captured.Close()
		if err := p.owners.Pins.AppendRevisionPin(p.ctx, executionID, captured.Revision); err != nil {
			return target, err
		}
		target.Exists, target.Before, target.source = true, append([]byte(nil), captured.Bytes...), captured.Revision
	}
	if newAbs != "" {
		pinned, err := p.owners.pinDestination(p.ctx, p.tc, executionID, newAbs)
		if err != nil {
			return target, err
		}
		target.destination = pinned.pin
		target.NewExists = pinned.pin.Mode != toolcontract.AbsentRevision
	}
	return target, nil
}

// compute applies one section to its captured bytes and decides
// GNU's outcome: applied, partly failed, skipped as already applied, or
// skipped for a missing or already existing file.
func (p *patchRun) compute(section *patchSection, opts patchapply.Options) {
	file, target := section.file, section.target
	hunks := len(file.TextFragments)
	if from := section.from; from != nil {
		// The earlier result is now this section's input; only this one lands.
		if from.change.Write {
			target.Before, target.Exists = from.change.After, true
		} else {
			target.Before, target.Exists = from.target.Before, from.target.Exists
		}
		from.change = PatchResult{}
	}
	switch {
	case section.from != nil:
	case file.IsNew && target.NewExists && !emptyFile(target.NewAbs):
		section.skipped = fmt.Sprintf("The next patch would create the file %s,\nwhich already exists!  Skipping patch.", section.display)
		section.text = ignoredHunks(file)
		return
	case !file.IsNew && !target.Exists:
		section.skipped = fmt.Sprintf("can't find file to patch: %s\nPerhaps you used the wrong -p or --strip option?\nNo file to patch.  Skipping patch.", section.display)
		section.text = ignoredHunks(file)
		return
	}
	text, _ := file.Apply(target.Before, opts)
	if hunks > 0 && !text.Hunks[0].Applied && !p.flag("-f") {
		if reversed, err := patchapply.Reverse(file); err == nil && patchapply.Applies(target.Before, reversed.TextFragments[:1], opts) {
			prefix := "Reversed"
			if p.flag("-R") {
				prefix = "Unreversed"
			}
			if !p.flag("-t") || p.flag("-N") {
				section.skipped = prefix + " (or previously applied) patch detected!  Skipping patch."
				section.text = ignoredHunks(file)
				return
			}
			section.reversed = prefix + " (or previously applied) patch detected!  Assuming -R.\n"
			section.file = reversed
			file = reversed
			text, _ = file.Apply(target.Before, opts)
		}
	}
	section.text = text
	if text.Failed == hunks && hunks > 0 {
		return
	}
	remove := file.IsDelete || (p.flag("-E") && len(text.Content) == 0)
	if file.IsDelete && len(text.Content) > 0 {
		section.keepReason = fmt.Sprintf("Not deleting file %s as content differs from patch", section.display)
		remove = false
	}
	renamed := target.OldAbs != "" && target.NewAbs != target.OldAbs && !file.IsCopy
	section.change = PatchResult{After: text.Content, Write: !remove, RemoveOld: remove || renamed}
	if section.change.Write {
		section.change.Mode = file.ModeChange()
	}
}

// emptyFile reports an existing empty file, which a creation may fill.
func emptyFile(abs string) bool {
	info, err := os.Stat(abs)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

func ignoredHunks(file patchapply.File) patchapply.Text {
	text := patchapply.Text{Failed: len(file.TextFragments)}
	for i, frag := range file.TextFragments {
		text.Hunks = append(text.Hunks, patchapply.Hunk{Number: i + 1, Header: frag.Header(), Line: int(frag.OldPosition), Reason: "ignored"})
	}
	return text
}

// review asks once for everything the patch changes, before its first file.
// A file that it only reads, or leaves as it is, is on that card where a path
// rule covers it.
func (p *patchRun) review() error {
	type step struct {
		target PatchTarget
		change PatchResult
		reads  []PatchStep
	}
	var reads []PatchStep
	var steps []step
	for _, section := range p.sections {
		if !section.change.Write && !section.change.RemoveOld || section.file.IsCopy {
			reads = append(reads, PatchStep{Target: section.target})
		}
		if section.change.Write {
			steps = append(steps, step{target: section.target, change: PatchResult{Write: true, After: section.change.After}})
		}
		if section.change.RemoveOld {
			steps = append(steps, step{target: section.target, change: PatchResult{RemoveOld: true}})
		}
	}
	if len(reads) > 0 {
		steps = append([]step{{reads: reads}}, steps...)
	}
	ctx, err := native.ReviewBatch(p.ctx, p.tc, steps, func(tc tools.ToolContext, next step) error {
		if next.reads != nil {
			_, err := p.owners.ReviewPatch(p.ctx, tc, next.reads)
			return err
		}
		_, err := p.owners.PublishPatchTarget(p.ctx, tc, next.target, next.change)
		return err
	})
	if err != nil {
		return err
	}
	p.ctx = ctx
	p.tc, err = p.owners.ReviewPatch(p.ctx, p.tc, reads)
	return err
}

// publish reports one section in GNU's wording and, outside
// --dry-run, lands its result.
func (p *patchRun) publish(section *patchSection) error {
	quiet := p.flag("-s")
	verb := "patching"
	if p.dryRun {
		verb = "checking"
	}
	if !quiet {
		_, _ = fmt.Fprintf(p.stdout, "%s file %s\n", verb, section.display)
	}
	_, _ = io.WriteString(p.stderr, section.reversed)
	text := section.text
	hunks := len(text.Hunks)
	if section.skipped != "" {
		_, _ = fmt.Fprintf(p.stderr, "%s\n%d out of %d %s ignored\n", section.skipped, hunks, hunks, plural(hunks, "hunk"))
		p.status = max(p.status, 1)
		return nil
	}
	for _, hunk := range text.Hunks {
		switch {
		case !hunk.Applied:
			_, _ = fmt.Fprintf(p.stderr, "Hunk #%d FAILED at %d.\n", hunk.Number, hunk.Line)
		case (hunk.Fuzz > 0 || hunk.Offset != 0) && !quiet:
			var msg bytes.Buffer
			fmt.Fprintf(&msg, "Hunk #%d succeeded at %d", hunk.Number, hunk.Line)
			if hunk.Fuzz > 0 {
				fmt.Fprintf(&msg, " with fuzz %d", hunk.Fuzz)
			}
			if hunk.Offset != 0 {
				fmt.Fprintf(&msg, " (offset %d %s)", hunk.Offset, plural(abs(hunk.Offset), "line"))
			}
			_, _ = fmt.Fprintf(p.stdout, "%s.\n", msg.String())
		}
	}
	if text.Failed > 0 {
		_, _ = fmt.Fprintf(p.stderr, "%d out of %d %s FAILED\n", text.Failed, hunks, plural(hunks, "hunk"))
		p.status = max(p.status, 1)
	}
	if section.keepReason != "" {
		_, _ = fmt.Fprintln(p.stderr, section.keepReason)
		p.status = max(p.status, 1)
	}
	if p.dryRun || (!section.change.Write && !section.change.RemoveOld) {
		return nil
	}
	effect, err := p.owners.PublishPatchTarget(p.ctx, p.tc, section.target, section.change)
	section.effect = effect
	if effect.Wrote || effect.Removed {
		p.effects++
	}
	return err
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
