package library

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/osv-scalibr/plugin"
	scalibrresult "github.com/google/osv-scalibr/result"

	"github.com/lycaon/lycaon/internal/scan"
)

func TestScalibrGapsRejectsIncompleteScan(t *testing.T) {
	result := &scalibrresult.ScanResult{Status: &plugin.ScanStatus{
		Status: plugin.ScanStatusPartiallySucceeded, FailureReason: "vulnerability database unavailable",
	}}
	if _, err := scalibrGaps(result, scan.DiagnosticSubject{}); err == nil || !strings.Contains(err.Error(), "vulnerability database unavailable") {
		t.Fatalf("error = %v", err)
	}
}

func TestScalibrGapsRejectsFailedPlugin(t *testing.T) {
	result := &scalibrresult.ScanResult{
		Status: &plugin.ScanStatus{Status: plugin.ScanStatusSucceeded},
		PluginStatus: []*plugin.Status{{Name: "vulnmatch/osvlocal", Status: &plugin.ScanStatus{
			Status: plugin.ScanStatusFailed, FailureReason: "database corrupt",
		}}},
	}
	if _, err := scalibrGaps(result, scan.DiagnosticSubject{}); err == nil || !strings.Contains(err.Error(), "vulnmatch/osvlocal") {
		t.Fatalf("error = %v", err)
	}
}

func TestScalibrGapsAcceptsCompleteScan(t *testing.T) {
	result := &scalibrresult.ScanResult{
		Status: &plugin.ScanStatus{Status: plugin.ScanStatusSucceeded},
		PluginStatus: []*plugin.Status{{Name: "vulnmatch/osvlocal", Status: &plugin.ScanStatus{
			Status: plugin.ScanStatusSucceeded,
		}}},
	}
	if _, err := scalibrGaps(result, scan.DiagnosticSubject{}); err != nil {
		t.Fatalf("scalibrGaps: %v", err)
	}
}

func TestScalibrGapsPartialScanPreservesFailedPlugin(t *testing.T) {
	result := &scalibrresult.ScanResult{
		Status: &plugin.ScanStatus{Status: plugin.ScanStatusPartiallySucceeded, FailureReason: "not all plugins succeeded"},
		PluginStatus: []*plugin.Status{
			{Name: "extractor", Status: &plugin.ScanStatus{Status: plugin.ScanStatusSucceeded}},
			{Name: "vulnmatch/osvlocal", Status: &plugin.ScanStatus{Status: plugin.ScanStatusFailed, FailureReason: "database unavailable"}},
		},
	}
	_, err := scalibrGaps(result, scan.DiagnosticSubject{})
	var failure *scalibrPluginFailure
	if !errors.As(err, &failure) || failure.name != "vulnmatch/osvlocal" || failure.status != int(plugin.ScanStatusFailed) || failure.reason != "database unavailable" {
		t.Fatalf("partial scan lost structured plugin failure: %v", err)
	}
	if !strings.Contains(err.Error(), "not all plugins succeeded") {
		t.Fatalf("partial scan lost aggregate failure: %v", err)
	}
}

func TestScalibrGapsFailsForAPluginThatNamesNoFile(t *testing.T) {
	result := &scalibrresult.ScanResult{
		Status: &plugin.ScanStatus{Status: plugin.ScanStatusPartiallySucceeded, FailureReason: "not all plugins succeeded"},
		PluginStatus: []*plugin.Status{
			{Name: "go/gomod", Status: &plugin.ScanStatus{
				Status: plugin.ScanStatusFailed, FileErrors: []*plugin.FileError{{FilePath: "go.mod", ErrorMessage: "could not extract"}},
			}},
			{Name: "vulnmatch/osvlocal", Status: &plugin.ScanStatus{Status: plugin.ScanStatusFailed, FailureReason: "database unavailable"}},
		},
	}
	gaps, err := scalibrGaps(result, scan.DiagnosticSubject{})
	var failure *scalibrPluginFailure
	if !errors.As(err, &failure) || failure.name != "vulnmatch/osvlocal" || gaps != nil {
		t.Fatalf("gaps = %v, error = %v", gaps, err)
	}
}
