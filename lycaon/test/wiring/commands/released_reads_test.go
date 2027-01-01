package commands

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A chat that still knows a reader that is gone gets a query in its place, and that query runs as it is.
func TestTheQueryOfAReleasedReaderRunsAsWritten(t *testing.T) {
	p := newProgramHost(t)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"recall", map[string]any{"query": "login timeout", "limit": float64(5)}},
		{"recall", map[string]any{"query": "login timeout", "widen": "project"}},
		{"read_findings", map[string]any{}},
		{"pack_board", map[string]any{}},
		{"pack_board", map[string]any{"detail_level": "compact"}},
	} {
		t.Run(c.tool, func(t *testing.T) {
			call, ok := recordrelations.StatementForCall(c.tool, c.args, nil)
			if !ok {
				t.Fatalf("no query stands for %v", c.args)
			}
			s := p.withClient(t, programModel(map[string]any{"command": recordsProgram(call.SQL + " SELECT 'read to ' || 'the end'")}), wire.CreateSessionRequest{}, "")
			s.coordinates(t)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.toolText(t); !strings.Contains(got, "read to the end") {
				t.Errorf("%s\nanswered %s", call.SQL, got)
			}
		})
	}
}
