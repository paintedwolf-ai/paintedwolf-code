package output

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/owenrumney/go-sarif/v2/sarif"
)

// sarifRun decodes the finding surface and what the run says about its own
// completion. Other optional metadata is not evidence.
type sarifRun struct {
	Tool        sarif.Tool        `json:"tool"`
	Invocations []sarifInvocation `json:"invocations"`
	// Results is nil when the tool never began its analysis.
	Results *[]*sarif.Result `json:"results"`
}

type sarifInvocation struct {
	ExecutionSuccessful            *bool               `json:"executionSuccessful"`
	ToolExecutionNotifications     []sarifNotification `json:"toolExecutionNotifications"`
	ToolConfigurationNotifications []sarifNotification `json:"toolConfigurationNotifications"`
}

type sarifNotification struct {
	Level     string            `json:"level"`
	Message   sarif.Message     `json:"message"`
	Locations []*sarif.Location `json:"locations"`
}

// mayOmitResults applies SARIF's meaning of a notification level: an error or
// a warning, which is also the default, leaves the results possibly incomplete.
func (n sarifNotification) mayOmitResults() bool {
	switch strings.ToLower(strings.TrimSpace(n.Level)) {
	case "note", "none":
		return false
	default:
		return true
	}
}

func (n sarifNotification) warning() api.ScanWarning {
	location := sarifLocations(n.Locations)[0]
	return api.ScanWarning{
		Kind: api.ScanWarningTargetUnscanned, File: location.URI,
		Message:   strings.TrimSpace(derefString(n.Message.Text)),
		StartLine: location.StartLine, StartColumn: location.StartColumn,
	}
}

func (run sarifRun) gaps() []api.ScanWarning {
	var gaps []api.ScanWarning
	for _, invocation := range run.Invocations {
		for _, notifications := range [][]sarifNotification{invocation.ToolConfigurationNotifications, invocation.ToolExecutionNotifications} {
			for _, notification := range notifications {
				if notification.mayOmitResults() {
					gaps = append(gaps, notification.warning())
				}
			}
		}
	}
	return gaps
}

func (run sarifRun) failed() bool {
	for _, invocation := range run.Invocations {
		if invocation.ExecutionSuccessful != nil && !*invocation.ExecutionSuccessful {
			return true
		}
	}
	return false
}
