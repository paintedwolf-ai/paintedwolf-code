package toolcommand

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/policycode"
)

func TestArgvShapeObservationCommandRequired(t *testing.T) {
	tr := ArgvShapeObservation("command", commandsurface.ErrArgvRequired)
	if tr == nil || tr.Code != policycode.CommandArgvRequired {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeObservationVerifyRequired(t *testing.T) {
	tr := ArgvShapeObservation("verify", commandsurface.ErrArgvRequired)
	if tr == nil || tr.Code != policycode.VerifyCommandUndeclared {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeObservationConflict(t *testing.T) {
	for _, tool := range []string{"command", "verify"} {
		tr := ArgvShapeObservation(tool, commandsurface.ErrArgvConflict)
		if tr == nil || tr.Code != policycode.CommandArgvConflict {
			t.Fatalf("%s: got %#v", tool, tr)
		}
	}
}

func TestArgvShapeObservationPipelineShape(t *testing.T) {
	tr := ArgvShapeObservation("command", commandsurface.ErrPipelineShape)
	if tr == nil || tr.Code != policycode.ToolArgsInvalid {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeObservationIgnoresOtherErrors(t *testing.T) {
	if tr := ArgvShapeObservation("command", errors.New("not argv shape")); tr != nil {
		t.Fatalf("got %#v", tr)
	}
	if tr := ArgvShapeObservation("read", commandsurface.ErrArgvRequired); tr != nil {
		t.Fatalf("got %#v", tr)
	}
	if tr := ArgvShapeObservation("command", nil); tr != nil {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeRejectCommandMissing(t *testing.T) {
	tr := ArgvShapeReject("command", map[string]any{"cwd": "."})
	if tr == nil || tr.Code != policycode.CommandArgvRequired {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeRejectVerifyMissing(t *testing.T) {
	tr := ArgvShapeReject("verify", map[string]any{"cwd": "."})
	if tr == nil || tr.Code != policycode.VerifyCommandUndeclared {
		t.Fatalf("got %#v", tr)
	}
}

func TestArgvShapeRejectConflict(t *testing.T) {
	args := map[string]any{"command": "go version", "pipeline": []any{"echo hi"}}
	tr := ArgvShapeReject("command", args)
	if tr == nil || tr.Code != policycode.CommandArgvConflict {
		t.Fatalf("got %#v", tr)
	}
}

func TestProgramSyntaxObservationKeepsTypedLocationWithoutRepair(t *testing.T) {
	_, err := commandsurfacetest.Admit(t, []byte("printf changed > ./output; if false; then trap dangerous; fi"), commandsurface.ParseOptions{})
	tr := ArgvShapeObservation("command", err)
	if tr == nil || tr.Code != policycode.CommandSyntaxUnsupported || tr.Data["source_start_byte"] != 42 {
		t.Fatalf("typed syntax observation = %#v", tr)
	}
	if _, repaired := tr.Data["replacement_args"]; repaired {
		t.Fatal("invented executable correction")
	}
	if other := ProgramSyntaxObservation("read", err); other != nil {
		t.Fatalf("non-program surface: %#v", other)
	}
	if other := ProgramSyntaxObservation("command", errors.New("COMMAND_SYNTAX_INVALID")); other != nil {
		t.Fatalf("prose selected parser control: %#v", other)
	}
}
