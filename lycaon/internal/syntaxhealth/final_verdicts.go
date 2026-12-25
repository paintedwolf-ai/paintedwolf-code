package syntaxhealth

import (
	"container/list"
	"crypto/sha256"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// maxFinalVerdicts holds what a few results of several thousand files bring.
const maxFinalVerdicts = 30_000

// finalVerdicts remembers whether contents parse. A verdict depends on the file's
// name and bytes alone, and judging open results asks for the same ones each time.
type finalVerdicts struct {
	mu    sync.Mutex
	limit int
	known map[verdictKey]*list.Element
	// used holds the verdicts, the latest one asked for first.
	used *list.List
}

type verdictKey struct {
	name    string
	content [sha256.Size]byte
}

type heldVerdict struct {
	key    verdictKey
	report Report
}

var processFinalVerdicts = newFinalVerdicts(maxFinalVerdicts)

func newFinalVerdicts(limit int) *finalVerdicts {
	return &finalVerdicts{limit: limit, known: map[verdictKey]*list.Element{}, used: list.New()}
}

// report returns what is known of the contents, or what analyze finds. A parse that
// did not finish says nothing about the contents and is not kept.
func (v *finalVerdicts) report(filename string, src []byte, analyze func() Report) Report {
	key := verdictKey{name: filepath.Base(strings.TrimSpace(filename)), content: sha256.Sum256(src)}
	if held, ok := v.held(key); ok {
		return held
	}
	report := analyze()
	if report.Status == StatusClean || report.Status == StatusBroken {
		v.keep(key, report)
	}
	return report
}

func (v *finalVerdicts) held(key verdictKey) (Report, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	element, ok := v.known[key]
	if !ok {
		return Report{}, false
	}
	v.used.MoveToFront(element)
	return cloneReport(element.Value.(heldVerdict).report), true
}

func (v *finalVerdicts) keep(key verdictKey, report Report) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.known[key]; ok {
		return
	}
	v.known[key] = v.used.PushFront(heldVerdict{key, cloneReport(report)})
	if v.used.Len() > v.limit {
		delete(v.known, v.used.Remove(v.used.Back()).(heldVerdict).key)
	}
}

func cloneReport(report Report) Report {
	report.Diagnostics = slices.Clone(report.Diagnostics)
	return report
}
