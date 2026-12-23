package specsync

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func hasSurfaceViolation(violations []secretSurfaceViolation, kind secretSurfaceViolationKind, surface string) bool {
	return slices.ContainsFunc(violations, func(v secretSurfaceViolation) bool {
		return v.kind == kind && v.surface == surface
	})
}

func TestCheckSecretScreenSurfacesDetectsBidirectionalDrift(t *testing.T) {
	sample := []string{
		string(secretmatch.SurfaceModel),
		string(secretmatch.SurfaceCommand),
	}
	sampleSet := map[string]bool{}
	for _, s := range sample {
		sampleSet[s] = true
	}
	unknown := undeclaredSurfaceOutside(sampleSet)

	if got := checkSecretScreenSurfaces(sample, sample); len(got) != 0 {
		t.Fatalf("clean check reported unexpected violations: %+v", got)
	}

	// OpenAPI declares a surface omitted from Go.
	omittedInGo := checkSecretScreenSurfaces(sample, sample[1:])
	if !hasSurfaceViolation(omittedInGo, secretSurfaceMissingInGo, sample[0]) {
		t.Fatalf("missing Go binding for %q not reported: %+v", sample[0], omittedInGo)
	}

	// OpenAPI adds an extra undeclared surface outside Go and the parser.
	extraInOpenAPI := checkSecretScreenSurfaces(append(append([]string(nil), sample...), unknown), sample)
	if !hasSurfaceViolation(extraInOpenAPI, secretSurfaceMissingInGo, unknown) ||
		!hasSurfaceViolation(extraInOpenAPI, secretSurfaceParserRejected, unknown) {
		t.Fatalf("extra OpenAPI surface %q not reported for both missing binding and parser rejection: %+v", unknown, extraInOpenAPI)
	}

	// Go declares a surface omitted from OpenAPI.
	omittedInOpenAPI := checkSecretScreenSurfaces(sample[1:], sample)
	if !hasSurfaceViolation(omittedInOpenAPI, secretSurfaceMissingInOpenAPI, sample[0]) {
		t.Fatalf("extra Go binding %q missing from OpenAPI not reported: %+v", sample[0], omittedInOpenAPI)
	}
}
