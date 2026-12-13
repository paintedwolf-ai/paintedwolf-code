package command

import (
	"errors"
	"hash/fnv"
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

func fnv64aBucket(s string, buckets uint64) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64() % buckets
}

// markSpilledDuplicates identifies duplicate entries among spilled paths using
// bounded O(MaxChangedFiles) memory via hash-partitioned passes over the single
// spool, returning a compact bitset where bit i is set iff spilled entry i is
// empty, already in prefixSeen, or a repeat of an earlier spilled entry.
func markSpilledDuplicates(tc tools.ToolContext, prefixSeen map[string]struct{}, spilledCount int) ([]uint64, int, error) {
	if spilledCount == 0 {
		return nil, 0, nil
	}
	numBuckets := uint64(max(1, (spilledCount+tools.MaxChangedFiles-1)/tools.MaxChangedFiles))
	dupBits := make([]uint64, (spilledCount+63)/64)
	setDup := func(idx int) { dupBits[idx/64] |= 1 << uint(idx%64) }
	isDup := func(idx int) bool { return (dupBits[idx/64] & (1 << uint(idx%64))) != 0 }

	uniqueSpilled := 0
	for bucket := range numBuckets {
		bucketSeen := make(map[string]struct{})
		idx := 0
		err := tc.Effects.Out.WalkSpilledChangedFiles(func(absPath string) error {
			cur := idx
			idx++
			if cur >= spilledCount {
				return nil
			}
			display := commandDirDisplay(tc, absPath)
			if display == "" {
				setDup(cur)
				return nil
			}
			if _, inPrefix := prefixSeen[display]; inPrefix {
				setDup(cur)
				return nil
			}
			if fnv64aBucket(display, numBuckets) != bucket {
				return nil
			}
			if _, exists := bucketSeen[display]; exists {
				setDup(cur)
				return nil
			}
			bucketSeen[display] = struct{}{}
			uniqueSpilled++
			return nil
		})
		if err != nil {
			return nil, 0, err
		}
	}
	_ = isDup
	return dupBits, uniqueSpilled, nil
}

// publishChangedFilesOverflow streams all unique recorded changed file paths
// (both in-memory and spilled) in exact first-seen order as unambiguous JSONL
// (one JSON-encoded string per line) into $output/<programID>.effects using
// bounded memory, returning the exact count of unique entries written.
func publishChangedFilesOverflow(tc tools.ToolContext, programID string, prefix []string, spilledCount int) (int, error) {
	if strings.TrimSpace(tc.Host.SessionOutputDir) == "" || tc.Effects.Out == nil {
		return len(prefix), nil
	}
	prefixSeen := make(map[string]struct{}, len(prefix))
	for _, entry := range prefix {
		prefixSeen[entry] = struct{}{}
	}
	dupBits, uniqueSpilled, err := markSpilledDuplicates(tc, prefixSeen, spilledCount)
	if err != nil {
		return 0, err
	}
	isDup := func(idx int) bool { return (dupBits[idx/64] & (1 << uint(idx%64))) != 0 }

	pr, pw := io.Pipe()
	writeErrCh := make(chan error, 1)
	go func() {
		writeLine := func(display string) error {
			encoded, err := literaljson.Marshal(display)
			if err != nil {
				return err
			}
			_, err = pw.Write(append(encoded, '\n'))
			return err
		}
		var err error
		for _, entry := range prefix {
			if err = writeLine(entry); err != nil {
				break
			}
		}
		if err == nil && spilledCount > 0 {
			idx := 0
			err = tc.Effects.Out.WalkSpilledChangedFiles(func(absPath string) error {
				cur := idx
				idx++
				if cur >= spilledCount || isDup(cur) {
					return nil
				}
				return writeLine(commandDirDisplay(tc, absPath))
			})
		}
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
	if err := errors.Join(publishErr, writeErr); err != nil {
		return 0, err
	}
	return len(prefix) + uniqueSpilled, nil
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
		totalUnique, pubErr := publishChangedFilesOverflow(run.tc, programID, effects, preOmitted)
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
