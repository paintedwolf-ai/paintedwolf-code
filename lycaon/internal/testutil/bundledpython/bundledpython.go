// Package bundledpython decides what a test does without the bundled Python.
// It imports no engine package, so the runtime's own tests can use it.
package bundledpython

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

const (
	imageVariable  = "PW_PORTABLE_PYTHON_IMAGE_DIR"
	engineVariable = "PW_PORTABLE_PYTHON_ENGINE_DIR"
)

// Required reports whether this run is meant to cover tests that need the
// bundled Python: it names one, or it asks for native qualification.
func Required() bool {
	return os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" ||
		named(imageVariable) != "" || named(engineVariable) != "" || named("PW_QUAL_ENGINE_ROOT") != ""
}

// Missing ends a test that has no bundled Python to run. A runtime that was
// found but did not start is a defect, so it fails in every run.
func Missing(t testing.TB, found bool, cause error) {
	t.Helper()
	if found || Required() {
		t.Fatalf("bundled Python is unavailable: %v", cause)
	}
	t.Skipf("bundled Python is not staged; scripts/portable-python/stage-bundled.sh stages it: %v", cause)
}

// ImageDir returns the image this run names, or ends the test.
func ImageDir(t testing.TB) string {
	t.Helper()
	return namedDir(t, imageVariable)
}

// EngineDir returns the native engine this run names, or ends the test.
func EngineDir(t testing.TB) string {
	t.Helper()
	return namedDir(t, engineVariable)
}

func namedDir(t testing.TB, variable string) string {
	t.Helper()
	dir := named(variable)
	if dir == "" {
		Missing(t, false, fmt.Errorf("%s is not set", variable))
	}
	return dir
}

func named(variable string) string { return strings.TrimSpace(os.Getenv(variable)) }
