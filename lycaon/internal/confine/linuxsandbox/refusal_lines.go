package linuxsandbox

import (
	"encoding/json"
	"io"
	"sync"
)

// ReportLine is one line of the action's feed: a refusal, or the approved host
// port a process now listens on.
type ReportLine struct {
	Refusal
	Listening uint16 `json:"listening,omitempty"`
}

// refusalLines writes one JSON line per report to the action's feed. A lost
// line degrades the record, never the decision.
type refusalLines struct {
	mu sync.Mutex
	// w is nil when the action has no refusal feed.
	w io.Writer
}

func (r *refusalLines) report(x Refusal) { r.write(ReportLine{Refusal: x}) }

func (r *refusalLines) listens(port uint16) { r.write(ReportLine{Listening: port}) }

func (r *refusalLines) write(x ReportLine) {
	if r == nil || r.w == nil {
		return
	}
	line, err := json.Marshal(x)
	if err != nil {
		return
	}
	r.mu.Lock()
	_, _ = r.w.Write(append(line, '\n'))
	r.mu.Unlock()
}
