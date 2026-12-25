package syntaxhealth

import (
	"container/list"
	"context"
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// maxVerdicts holds what a few results of several thousand files bring. A verdict
// keeps at most maxDiagnostics faults, each with a clamped line of the source.
const maxVerdicts = 30_000

// verdicts remembers how contents parse. A verdict depends on the language and the
// bytes alone, so an edit, a landing and every look at open results share it. They
// are gone with the process, and so with the parser that found them.
type verdicts struct {
	mu    sync.Mutex
	limit int
	known map[verdictKey]*list.Element
	// used holds the verdicts, the latest one asked for first.
	used *list.List
	// parsing are the contents someone parses now. Each closes when that ends.
	parsing map[verdictKey]chan struct{}
}

type verdictKey struct {
	language string
	content  [sha256.Size]byte
}

type heldVerdict struct {
	key    verdictKey
	report Report
}

var processVerdicts = newVerdicts(maxVerdicts)

func newVerdicts(limit int) *verdicts {
	return &verdicts{limit: limit, known: map[verdictKey]*list.Element{}, used: list.New(), parsing: map[verdictKey]chan struct{}{}}
}

// verdict says how one file parses. Contents that are known, or that someone is
// parsing, are not parsed again.
func verdict(ctx context.Context, langName, filename string, src []byte) Report {
	analyze := func() Report { return Analyze(ctx, langName, filename, src, tsparse.Validation) }
	if ctx.Err() != nil {
		return analyze()
	}
	entry := resolveEntry(ctx, langName, filename, src)
	if entry == nil || entry.Language == nil || !supported(entry.Name) {
		return Report{Status: StatusUnsupported}
	}
	return processVerdicts.report(ctx, verdictKey{entry.Name, sha256.Sum256(src)}, func() Report {
		// One file holds a processor at a time, so results with many files take turns.
		// An edit or a landing waits for few parses: a look asks for no more at once
		// than there are places.
		release, err := backgroundwork.Process().Acquire(ctx, backgroundwork.Request{
			Priority: backgroundwork.PriorityInteractive, Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU},
		})
		if err == nil {
			defer release()
		}
		return analyze()
	})
}

// report returns what is known of the contents, or what analyze finds. A parse that
// did not finish says nothing about the contents and is not kept.
func (v *verdicts) report(ctx context.Context, key verdictKey, analyze func() Report) Report {
	for {
		v.mu.Lock()
		if element, ok := v.known[key]; ok {
			v.used.MoveToFront(element)
			v.mu.Unlock()
			return cloneReport(element.Value.(heldVerdict).report)
		}
		other, busy := v.parsing[key]
		if !busy {
			v.parsing[key] = make(chan struct{})
			v.mu.Unlock()
			return v.parse(key, analyze)
		}
		v.mu.Unlock()
		select {
		case <-other:
		case <-ctx.Done():
			return analyze()
		}
	}
}

func (v *verdicts) parse(key verdictKey, analyze func() Report) (report Report) {
	defer func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		if report.Status == StatusClean || report.Status == StatusBroken {
			v.keep(key, cloneReport(report))
		}
		close(v.parsing[key])
		delete(v.parsing, key)
	}()
	return analyze()
}

// keep stores a verdict. The caller holds mu.
func (v *verdicts) keep(key verdictKey, report Report) {
	v.known[key] = v.used.PushFront(heldVerdict{key, report})
	if v.used.Len() > v.limit {
		delete(v.known, v.used.Remove(v.used.Back()).(heldVerdict).key)
	}
}

func cloneReport(report Report) Report {
	report.Diagnostics = slices.Clone(report.Diagnostics)
	return report
}
