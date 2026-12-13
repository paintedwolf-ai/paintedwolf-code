package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// enrichAccumulator holds the result body and the codes raised against it.
type enrichAccumulator struct {
	body  string
	facts ToolResultFacts
}

func newEnrichAccumulator(body string, raised ToolResultFacts) *enrichAccumulator {
	return &enrichAccumulator{body: body, facts: raised}
}

// raise records a banner. Empty msg falls back to the code.
func (a *enrichAccumulator) raise(code policycode.Code, msg string) bool {

	if code.IsZero() {
		return false
	}
	if a.facts.HasCode(code) {
		return false
	}
	a.render(code, msg)
	return true
}

// render appends code's banner and records it as rendered.
func (a *enrichAccumulator) render(code policycode.Code, msg string) {
	if strings.TrimSpace(msg) == "" {
		msg = code.String()
	}
	a.body = AppendOutputBanner(a.body, code.String(), msg)
	a.facts = a.facts.WithRendered(code)
}

func (a *enrichAccumulator) raiseRejection(code policycode.Code, msg string) bool {
	if !a.raise(code, msg) {
		return false
	}
	a.facts = a.facts.WithOutcome(api.ToolResultOutcomeRejected)
	return true
}

// appendLine adds a trailing line with no code. Duplicate lines are dropped.
func (a *enrichAccumulator) appendLine(line string) {
	line = strings.TrimSpace(line)
	if line == "" || strings.Contains(a.body, line) {
		return
	}
	if strings.TrimSpace(a.body) == "" {
		a.body = line
		return
	}
	a.body += "\n\n" + line
}
