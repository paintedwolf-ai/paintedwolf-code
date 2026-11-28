package evidence

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

type verbatimShapeVerifier struct{}

func (verbatimShapeVerifier) Verify(rec Record, claim Claim) (bool, string) {
	if strings.TrimSpace(claim.Excerpt) == "" {
		return true, ""
	}
	if rec.Kind == "command" && rec.Fidelity == FidelityOpaque && rec.SourceTool == "command" {
		rec.Body = commandExcerptBodies(rec.Body)
	}
	if excerptInRecordBodies(rec, claim.Excerpt) {
		return true, ""
	}
	return false, ""
}

// commandExcerptBodies reads the receipt prefix stored by BuildProgramObservation.
// Only its output can support a quote. The prefix and JSON envelope describe custody.
func commandExcerptBodies(bodies []string) []string {
	var output []string
	for _, body := range bodies {
		header, content, _ := strings.Cut(body, "\n\n")
		program, state, _ := strings.Cut(header, "\n")
		id, hasProgram := strings.CutPrefix(program, "program_id: ")
		if !hasProgram {
			output = append(output, body)
			continue
		}
		state, status, _ := strings.Cut(state, "\n")
		state, _ = strings.CutPrefix(state, "state: ")
		receipt := api.CommandProgramReceipt{ID: id, State: state}
		if code, err := strconv.Atoi(strings.TrimPrefix(status, "status_code: ")); err == nil {
			receipt.StatusCode = &code
		}
		if !strings.HasPrefix(strings.TrimSpace(content), "{") {
			output = append(output, content)
			continue
		}
		if result, _, ok := toolpresentation.DecodeCommandResult(content, &receipt); ok {
			stdout, stderr := result.Streams()
			output = append(output, stdout, stderr)
		}
	}
	return output
}
