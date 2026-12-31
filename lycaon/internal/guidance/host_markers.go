package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// Markers the host writes into blocks it composed; matching one reads back
// machine state. Markers that internal/evidence or Den also read live in
// internal/hostmarker.
const (
	markerToolFeedback = hostmarker.GuidanceBlockOpen + "Tool feedback"
	markerSpecPosture  = hostmarker.GuidanceBlockOpen + "Spec posture"
	markerRequiredNext = hostmarker.GuidanceBlockOpen + "REQUIRED NEXT"
	markerRejected     = hostmarker.Rejected
	codeLinePrefix     = hostmarker.CodeLine
)

// Worker charter markers — the rows carrying a leg's scope and assignment.
// Prompt assembly reads them back to pin those rows through the context fit.
const (
	MarkerWorkerTaskPreamble   = "<!-- lycaon-worker-task-preamble:v1 -->"
	MarkerWorkerTaskAssignment = "<!-- lycaon-worker-task-assignment:v1 -->"
)

// CarriesWorkerCharter reports whether content carries a leg's scope or assignment.
func CarriesWorkerCharter(content string) bool {
	return strings.Contains(content, MarkerWorkerTaskPreamble) ||
		strings.Contains(content, MarkerWorkerTaskAssignment)
}
