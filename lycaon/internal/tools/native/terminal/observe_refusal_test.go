package terminal

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestSendRefusesUnsupportedObservationBeforeWritingTerminal(t *testing.T) {
	for _, observe := range []any{true, "unsupported"} {
		out, err := SendHandler(nil)(t.Context(), map[string]any{"id": "terminal", "input": "must not write", "observe": observe}, tools.ToolContext{})
		var rejection *toolrejection.ToolReject
		if out != "" || !errors.As(err, &rejection) || rejection.Code != policycode.ToolArgsInvalid {
			t.Fatalf("out=%q error=%v", out, err)
		}
	}
}

// Malformed terminal arguments are refused with their code before any
// terminal is opened, read or written.
func TestTerminalHandlersRefuseMalformedArgumentsWithTheirCode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler tools.ToolHandler
		args    map[string]any
		code    policycode.Code
	}{
		{"close without id", CloseHandler(nil), map[string]any{}, policycode.TerminalIdRequired},
		{"read without id", ReadHandler(nil), map[string]any{"id": " "}, policycode.TerminalIdRequired},
		{"read max bytes below range", ReadHandler(nil), map[string]any{"id": "t", "max_bytes": float64(1)}, policycode.ToolArgsInvalid},
		{"read max bytes above range", ReadHandler(nil), map[string]any{"id": "t", "max_bytes": float64(maxTerminalReadBytes + 1)}, policycode.ToolArgsInvalid},
		{"send without id", SendHandler(nil), map[string]any{"input": "x"}, policycode.TerminalIdRequired},
		{"send without input", SendHandler(nil), map[string]any{"id": "t"}, policycode.ToolArgsInvalid},
		{"snapshot without id", SnapshotHandler(nil), map[string]any{}, policycode.TerminalIdRequired},
		{"open with scalar winsize", OpenHandler(nil), map[string]any{"command": "sh", "winsize": "80x24"}, policycode.ToolArgsInvalid},
		{"open with a reserved env name", OpenHandler(nil), map[string]any{"command": "sh", "env": map[string]any{"GIT_EXEC_PATH": "/x"}}, policycode.EnvKeyInvalid},
		{"open with non-string env", OpenHandler(nil), map[string]any{"command": "sh", "env": map[string]any{"A": float64(1)}}, policycode.ToolArgsInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.handler(t.Context(), tc.args, tools.ToolContext{})
			var rejection *toolrejection.ToolReject
			if out != "" || !errors.As(err, &rejection) || rejection.Code != tc.code {
				t.Fatalf("out=%q error=%v, want %v", out, err, tc.code)
			}
		})
	}
}
