package command

import (
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/scratch"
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
		has = len(o.ChangedFiles) > 0 || o.ChangedFilesOmitted > 0
	})
	return has
}

func snapshotChangedFiles(tc tools.ToolContext) ([]string, int) {
	if tc.Effects.Out == nil {
		return nil, 0
	}
	var raw []string
	var preOmitted int
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		raw = append([]string(nil), o.ChangedFiles...)
		preOmitted = o.ChangedFilesOmitted
	})
	if len(raw) == 0 {
		return nil, preOmitted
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
	return out, preOmitted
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

	// Verify whether zero-prefix overflow metadata fits the budget; if not,
	// degrade cleanly so serialized output never exceeds budget when base fits.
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

// publishChangedFilesOverflow streams all recorded changed file paths (both
// in-memory and spilled) as unambiguous JSONL (one JSON-encoded string per
// line) into $output/<programID>.effects without loading spilled entries into
// memory.
func publishChangedFilesOverflow(tc tools.ToolContext, programID string) error {
	if strings.TrimSpace(tc.Host.SessionOutputDir) == "" || tc.Effects.Out == nil {
		return nil
	}
	pr, pw := io.Pipe()
	writeErrCh := make(chan error, 1)
	go func() {
		seen := make(map[string]struct{}, tools.MaxChangedFiles)
		err := tc.Effects.Out.WalkChangedFiles(func(absPath string) error {
			display := commandDirDisplay(tc, absPath)
			if display == "" {
				return nil
			}
			if _, dup := seen[display]; dup {
				return nil
			}
			if len(seen) < tools.MaxChangedFiles {
				seen[display] = struct{}{}
			}
			encoded, err := literaljson.Marshal(display)
			if err != nil {
				return err
			}
			_, err = pw.Write(append(encoded, '\n'))
			return err
		})
		_ = pw.CloseWithError(err)
		writeErrCh <- err
	}()
	publishErr := scratch.PublishCommandOutput(
		tc.Host.SessionOutputDir,
		scratch.CommandOutput{ProgramID: programID, Stream: "effects"},
		pr,
	)
	_ = pr.Close()
	writeErr := <-writeErrCh
	return errors.Join(publishErr, writeErr)
}

func applyChangedFiles(run *programRun, out ProgramOutcome) (ProgramOutcome, error) {
	if run.tc.Effects.Out != nil {
		defer func() { _ = run.tc.Effects.Out.CloseChangedFilesSpool() }()
	}
	effects, preOmitted := snapshotChangedFiles(run.tc)
	if len(effects) == 0 && preOmitted == 0 {
		return out, nil
	}
	programID := run.root.Identity.ProgramID
	effectsPath := ""
	if strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
		effectsPath = "$output/" + programID + ".effects"
	}
	fitted, err := fitChangedFiles(out, effects, preOmitted, CommandOutputBudget(run.tc.Host.ModelContextWindow), effectsPath)
	if err != nil {
		return ProgramOutcome{}, err
	}
	overflowed := preOmitted > 0 || fitted.ChangedFilesTruncated || fitted.OmittedChangedFiles > 0 || len(fitted.ChangedFiles) < len(effects)
	if overflowed {
		if fitted.ChangedFilesPath != "" {
			if err := publishChangedFilesOverflow(run.tc, programID); err != nil {
				return ProgramOutcome{}, err
			}
		}
		if run.tc.Effects.Out != nil {
			run.tc.Effects.Out.TruncateSourceContext()
		}
	}
	return fitted, nil
}
