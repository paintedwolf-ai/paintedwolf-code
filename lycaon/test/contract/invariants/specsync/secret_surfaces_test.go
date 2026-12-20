package specsync

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestCheckSecretScreenSurfacesDetectsOmittedBindingAndOpenAPIDrift(t *testing.T) {
	sample := []string{
		string(secretmatch.SurfaceModel),
		string(secretmatch.SurfaceCommand),
	}

	var cleanReports []string
	checkSecretScreenSurfaces(sample, sample, func(format string, args ...any) {
		cleanReports = append(cleanReports, fmt.Sprintf(format, args...))
	})
	if len(cleanReports) != 0 {
		t.Fatalf("clean check reported unexpected violations: %v", cleanReports)
	}

	var omittedReports []string
	checkSecretScreenSurfaces(sample, sample[1:], func(format string, args ...any) {
		omittedReports = append(omittedReports, fmt.Sprintf(format, args...))
	})
	if len(omittedReports) == 0 || !strings.Contains(strings.Join(omittedReports, "\n"), sample[0]) {
		t.Fatalf("omitted binding for %q was not reported: %v", sample[0], omittedReports)
	}

	var driftReports []string
	checkSecretScreenSurfaces(append(append([]string(nil), sample...), "undeclared_wire_surface"), sample, func(format string, args ...any) {
		driftReports = append(driftReports, fmt.Sprintf(format, args...))
	})
	if len(driftReports) < 2 || !strings.Contains(strings.Join(driftReports, "\n"), "undeclared_wire_surface") {
		t.Fatalf("OpenAPI drift was not reported for both missing binding and ParseScreenSurface rejection: %v", driftReports)
	}
}
