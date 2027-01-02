package library

import (
	"fmt"
	"strings"

	"github.com/google/osv-scalibr/plugin"
	scalibrresult "github.com/google/osv-scalibr/result"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

type scalibrPluginFailure struct {
	name   string
	status int
	reason string
}

func (f *scalibrPluginFailure) Error() string {
	return fmt.Sprintf("scalibr plugin %q did not complete: status=%d reason=%s", f.name, f.status, f.reason)
}

// scalibrPluginGaps returns the files that plugins could not read. A plugin
// that stopped without naming a file leaves no account of what it missed, so it
// fails the scan.
func scalibrPluginGaps(states []*plugin.Status, subject scan.DiagnosticSubject) ([]api.ScanWarning, error) {
	unread := &unreadFiles{}
	for _, state := range states {
		if state != nil && state.Status != nil {
			if state.Status.Status == plugin.ScanStatusSucceeded {
				continue
			}
			if len(state.Status.FileErrors) > 0 {
				for _, failed := range state.Status.FileErrors {
					unread.add(unreadFile{path: failed.FilePath, reader: state.Name},
						scan.DiagnosticExcerpt(subject, []byte(state.Name+": "+failed.ErrorMessage)))
				}
				continue
			}
		}
		failure := &scalibrPluginFailure{name: "unknown", status: int(plugin.ScanStatusUnspecified)}
		if state != nil {
			failure.name = state.Name
			if state.Status != nil {
				failure.status = int(state.Status.Status)
				failure.reason = strings.TrimSpace(state.Status.FailureReason)
			}
		}
		return nil, failure
	}
	return unread.gaps(), nil
}

// scalibrGaps returns what a finished scan could not read, or why the scan did
// not finish.
func scalibrGaps(result *scalibrresult.ScanResult, subject scan.DiagnosticSubject) ([]api.ScanWarning, error) {
	if result == nil || result.Status == nil {
		return nil, fmt.Errorf("scalibr scan returned no status")
	}
	gaps, failure := scalibrPluginGaps(result.PluginStatus, subject)
	// The aggregate is partial whenever a plugin is not done; files it named
	// account for that.
	accounted := result.Status.Status == plugin.ScanStatusSucceeded ||
		(result.Status.Status == plugin.ScanStatusPartiallySucceeded && len(gaps) > 0)
	if !accounted {
		aggregate := fmt.Sprintf("scalibr scan did not complete: status=%d reason=%s", result.Status.Status, strings.TrimSpace(result.Status.FailureReason))
		if failure != nil {
			return nil, fmt.Errorf("%s: %w", aggregate, failure)
		}
		return nil, fmt.Errorf("%s", aggregate)
	}
	return gaps, failure
}
