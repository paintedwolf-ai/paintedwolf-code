package command

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const minChangedFilesReceiptReserve = 2 << 10

func hasChangedFiles(tc tools.ToolContext) bool {
	if tc.Effects.Out == nil {
		return false
	}
	var has bool
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		has = len(o.ChangedFiles) > 0 || o.ChangedFilesOmitted > 0 || o.ChangedFilesIncomplete
	})
	return has
}

func snapshotChangedFiles(tc tools.ToolContext) (effects []string, preOmitted int, incomplete bool) {
	if tc.Effects.Out == nil {
		return nil, 0, false
	}
	var raw []string
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		raw = append([]string(nil), o.ChangedFiles...)
		preOmitted = o.ChangedFilesOmitted
		incomplete = o.ChangedFilesIncomplete
	})
	if len(raw) == 0 {
		return nil, preOmitted, incomplete
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, absPath := range raw {
		display := commandDirDisplay(tc, absPath)
		if display == "" {
			continue
		}
		if _, dup := seen[display]; dup {
			continue
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	return out, preOmitted, incomplete
}

// fitChangedFiles keeps the longest prefix of effects in effect order whose
// actual serialized JSON receipt bytes (including JSON escaping and overflow
// metadata when truncated) fit within budget. preOmitted carries any overflow
// already spilled past tools.MaxChangedFiles. When even a zero-prefix overflow
// receipt exceeds budget, it degrades overflow fields so the serialized outcome
// still respects budget whenever base itself fits.
func fitChangedFiles(base ProgramOutcome, effects []string, preOmitted, budget int, effectsPath string) (ProgramOutcome, error) {
	if len(effects) == 0 && preOmitted == 0 {
		return base, nil
	}
	if preOmitted == 0 {
		full := base
		full.ChangedFiles = effects
		encoded, err := literaljson.Marshal(full)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(encoded) <= budget {
			return full, nil
		}
	}

	candidate := func(prefixLen int) ProgramOutcome {
		c := base
		if prefixLen > 0 {
			c.ChangedFiles = effects[:prefixLen]
		}
		c.OmittedChangedFiles = preOmitted + (len(effects) - prefixLen)
		c.ChangedFilesPath = effectsPath
		c.ChangedFilesTruncated = true
		return c
	}

	zero := candidate(0)
	zeroBytes, err := literaljson.Marshal(zero)
	if err != nil {
		return ProgramOutcome{}, err
	}
	if len(zeroBytes) > budget {
		totalOmitted := preOmitted + len(effects)
		for _, fallback := range []ProgramOutcome{
			func() ProgramOutcome {
				c := base
				c.OmittedChangedFiles = totalOmitted
				c.ChangedFilesTruncated = true
				return c
			}(),
			func() ProgramOutcome {
				c := base
				c.ChangedFilesTruncated = true
				return c
			}(),
		} {
			b, err := literaljson.Marshal(fallback)
			if err != nil {
				return ProgramOutcome{}, err
			}
			if len(b) <= budget {
				return fallback, nil
			}
		}
		return base, nil
	}

	maxPrefix := len(effects) - 1
	if preOmitted > 0 {
		maxPrefix = len(effects)
	}
	if maxPrefix < 0 {
		maxPrefix = 0
	}
	lo, hi := 0, maxPrefix
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		c := candidate(mid)
		b, err := literaljson.Marshal(c)
		if err != nil {
			return ProgramOutcome{}, err
		}
		if len(b) <= budget {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return candidate(best), nil
}

func populateOutcomeStreams(out *ProgramOutcome, staged screenedProgramOutputs) {
	out.Outputs = nil
	out.Truncated = false
	out.Stdout, out.StdoutRef = "", ""
	out.Stderr, out.StderrRef = "", ""
	for _, stream := range staged {
		window := stream.window
		if window.OutputPath != "" {
			out.Outputs = append(out.Outputs, window)
			out.Truncated = out.Truncated || window.Truncated
		}
		if stream.name == "stdout" {
			out.Stdout, out.StdoutRef = stream.inline, window.Ref
		} else {
			out.Stderr, out.StderrRef = stream.inline, window.Ref
		}
	}
}

func reWindowProgramStream(ctx context.Context, run *programRun, output *screenedProgramOutput, budget int) error {
	program := run.root.Identity.ProgramID
	reference := "output:program:" + program + ":" + output.name
	outputPath := "$output/" + program + "." + output.name
	body, err := output.spill.Open(ctx)
	if err != nil {
		return err
	}
	sample, err := sampleOutput(body, budget)
	if err := errors.Join(err, body.Close()); err != nil {
		return err
	}
	complete := !output.stream.truncated && output.spill.Complete
	inline, window, ranges, err := sample.window(ctx, programRunOutputReach(ctx, run), output.name, reference, outputPath, complete)
	if err != nil {
		return err
	}
	window.Limit = outputDeliveryLimit(output.spill.Failure)
	output.budget = budget
	output.inline = inline
	output.window = window
	output.ranges = ranges
	return nil
}

// fitStagedStreamsToReceiptBudget shrinks and re-windows inline stdout/stderr
// streams whenever JSON escaping or metadata pushes the serialized receipt
// (including overflow pointer metadata when changed files are present) over
// CommandOutputBudget, keeping Outputs windows and retained ranges accurate.
func (r *ProgramRuntime) fitStagedStreamsToReceiptBudget(
	ctx context.Context,
	run *programRun,
	outputs *invocation.ProgramOutputRetention,
	staged screenedProgramOutputs,
	out *ProgramOutcome,
) error {
	if len(staged) == 0 || !hasChangedFiles(run.tc) {
		return nil
	}
	totalBudget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	effects, preOmitted, incomplete := snapshotChangedFiles(run.tc)
	programID := run.root.Identity.ProgramID
	effectsPath := ""
	if !incomplete && strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
		effectsPath = "$output/" + programID + ".effects"
	}

	probeFits := func(base ProgramOutcome) (bool, error) {
		probe := base
		probe.OmittedChangedFiles = max(1, len(effects)+preOmitted)
		probe.ChangedFilesPath = effectsPath
		probe.ChangedFilesTruncated = true
		encoded, err := literaljson.Marshal(probe)
		if err != nil {
			return false, err
		}
		return len(encoded) <= totalBudget, nil
	}

	if fits, err := probeFits(*out); err != nil || fits {
		return err
	}

	var stdoutTotal, stderrTotal int
	currentBudget := 0
	for _, s := range staged {
		currentBudget += s.budget
		if s.name == "stdout" {
			stdoutTotal = int(s.window.TotalBytes)
		} else {
			stderrTotal = int(s.window.TotalBytes)
		}
	}

	applyStreamBudget := func(budget int) error {
		outB, errB := splitStreamBudgets(budget, stdoutTotal, stderrTotal)
		for i := range staged {
			b := errB
			if staged[i].name == "stdout" {
				b = outB
			}
			if err := reWindowProgramStream(ctx, run, &staged[i], b); err != nil {
				return err
			}
		}
		populateOutcomeStreams(out, staged)
		return nil
	}

	lo, hi := 0, currentBudget
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		if err := applyStreamBudget(mid); err != nil {
			return err
		}
		fits, err := probeFits(*out)
		if err != nil {
			return err
		}
		if fits {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if err := applyStreamBudget(best); err != nil {
		return err
	}
	if outputs != nil {
		for _, stream := range staged {
			if err := outputs.AttachDeliveryWindow(ctx, programID, stream.window); err != nil {
				return err
			}
		}
	}
	return nil
}

func applyChangedFiles(run *programRun, out ProgramOutcome) (ProgramOutcome, error) {
	if run.tc.Effects.Out != nil {
		defer func() { _ = run.tc.Effects.Out.CloseChangedFilesSpool() }()
	}
	effects, preOmitted, incomplete := snapshotChangedFiles(run.tc)
	if len(effects) == 0 && preOmitted == 0 && !incomplete {
		return out, nil
	}
	programID := run.root.Identity.ProgramID
	budget := CommandOutputBudget(run.tc.Host.ModelContextWindow)
	effectsPath := ""
	if !incomplete && strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
		effectsPath = "$output/" + programID + ".effects"
	}

	fitted, err := fitChangedFiles(out, effects, preOmitted, budget, effectsPath)
	if err != nil {
		return ProgramOutcome{}, err
	}
	overflowed := incomplete || preOmitted > 0 || fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles > 0 || len(fitted.ChangedFiles) < len(effects)
	if !overflowed {
		return fitted, nil
	}

	if run.tc.Effects.Out != nil {
		run.tc.Effects.Out.TruncateSourceContext()
	}
	if incomplete {
		fitted.ChangedFilesTruncated = true
		fitted.ChangedFilesPath = ""
		return fitted, nil
	}
	if fitted.ChangedFilesPath != "" {
		totalUnique, pubErr := publishChangedFilesOverflowWithChunkCap(run.tc, programID, effects, preOmitted > 0, defaultSpillDedupChunkCap)
		if pubErr != nil {
			// Never advertise an incomplete overflow page as complete; preserve
			// committed effects and truncation without failing the command.
			fallback, fitErr := fitChangedFiles(out, effects, preOmitted, budget, "")
			if fitErr != nil {
				return ProgramOutcome{}, fitErr
			}
			fallback.ChangedFilesTruncated = true
			fallback.ChangedFilesPath = ""
			return fallback, nil
		}
		if exactPreOmitted := totalUnique - len(effects); exactPreOmitted != preOmitted {
			fitted, err = fitChangedFiles(out, effects, exactPreOmitted, budget, effectsPath)
			if err != nil {
				return ProgramOutcome{}, err
			}
		}
	}
	return fitted, nil
}
