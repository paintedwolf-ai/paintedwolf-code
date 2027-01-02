package output

import (
	"strings"

	"github.com/owenrumney/go-sarif/v2/sarif"

	"github.com/lycaon/lycaon/pkg/api"
)

// sarifRun decodes the finding surface and what the run says about its own
// completion. Other optional metadata is not evidence.
type sarifRun struct {
	Tool        sarif.Tool        `json:"tool"`
	Invocations []sarifInvocation `json:"invocations"`
	// Results is nil when the tool never began its analysis.
	Results *[]*sarifResult `json:"results"`
}

// sarifLocation avoids go-sarif's uint Location.ID and ArtifactLocation.Index;
// SARIF 2.1.0 defaults both to -1.
type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation *sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarif.Region          `json:"region"`
}

type sarifArtifactLocation struct {
	URI *string `json:"uri"`
}

func sarifToLocations(in []*sarifLocation) []*sarif.Location {
	if len(in) == 0 {
		return nil
	}
	out := make([]*sarif.Location, 0, len(in))
	for _, loc := range in {
		if loc == nil {
			out = append(out, nil)
			continue
		}
		var pl *sarif.PhysicalLocation
		if loc.PhysicalLocation != nil {
			pl = &sarif.PhysicalLocation{Region: loc.PhysicalLocation.Region}
			if loc.PhysicalLocation.ArtifactLocation != nil {
				pl.ArtifactLocation = &sarif.ArtifactLocation{URI: loc.PhysicalLocation.ArtifactLocation.URI}
			}
		}
		out = append(out, &sarif.Location{PhysicalLocation: pl})
	}
	return out
}

type sarifResult struct {
	sarif.Result
	Locations        []*sarifLocation `json:"locations"`
	RelatedLocations []*sarifLocation `json:"relatedLocations"`
}

func (r *sarifResult) toSARIF() *sarif.Result {
	if r == nil {
		return nil
	}
	res := r.Result
	res.Locations = sarifToLocations(r.Locations)
	res.RelatedLocations = sarifToLocations(r.RelatedLocations)
	return &res
}

type sarifInvocation struct {
	ExecutionSuccessful            *bool               `json:"executionSuccessful"`
	ToolExecutionNotifications     []sarifNotification `json:"toolExecutionNotifications"`
	ToolConfigurationNotifications []sarifNotification `json:"toolConfigurationNotifications"`
}

type sarifNotification struct {
	Level     string           `json:"level"`
	Message   sarif.Message    `json:"message"`
	Locations []*sarifLocation `json:"locations"`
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
	location := sarifLocations(sarifToLocations(n.Locations))[0]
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
