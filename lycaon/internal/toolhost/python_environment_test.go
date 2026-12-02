package toolhost

import (
	"errors"
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestGuestEnvironmentPreservesProgramExportsAndRuntimeNames(t *testing.T) {
	snapshot := map[string]string{"TMPDIR": "ignored", "TMP": "ignored", "TEMP": "ignored", "PYTHONDONTWRITEBYTECODE": "ignored", "PYTHONPATH": "ignored", "PYTHONUSERBASE": "ignored", "PYTHONSTARTUP": "ignored", "GRAFANA_PASS": "reference", "OTHER": "bound"}
	p := new(portablePythonRunner)
	ctx := toolexecution.WithSecretBindings(t.Context(), snapshot)
	got, err := p.guestEnvironment(ctx, tools.ToolContext{}, map[string]string{"TOKEN": "reference", "OTHER": "exported"})
	if err != nil || !maps.Equal(got, map[string]string{"GRAFANA_PASS": "reference", "TOKEN": "reference", "OTHER": "exported"}) {
		t.Fatal("guest environment disagrees with visible and exported names")
	}
	if snapshot["OTHER"] != "bound" {
		t.Fatal("program export mutated the invocation binding snapshot")
	}
}

func TestGuestEnvironmentLookupErrorStopsInvocation(t *testing.T) {
	failed := errors.New("binding store unavailable")
	ctx := toolexecution.WithSecretBindingLoader(t.Context(), func() (map[string]string, error) { return nil, failed })
	if env, err := new(portablePythonRunner).guestEnvironment(ctx, tools.ToolContext{}, nil); env != nil || !errors.Is(err, failed) {
		t.Fatal("guest binding lookup did not fail closed")
	}
}
