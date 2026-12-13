package command

import (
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
// already capped during in-memory collection (tools.MaxChangedFiles).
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

func applyChangedFiles(run *programRun, out ProgramOutcome) (ProgramOutcome, error) {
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
	if fitted.OmittedChangedFiles > 0 {
		if strings.TrimSpace(run.tc.Host.SessionOutputDir) != "" {
			body := strings.Join(effects, "\n") + "\n"
			if err := scratch.PublishCommandOutput(
				run.tc.Host.SessionOutputDir,
				scratch.CommandOutput{ProgramID: programID, Stream: "effects"},
				strings.NewReader(body),
			); err != nil {
				return ProgramOutcome{}, err
			}
		}
		if run.tc.Effects.Out != nil {
			run.tc.Effects.Out.TruncateSourceContext()
		}
	}
	return fitted, nil
}
