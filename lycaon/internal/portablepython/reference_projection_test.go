package portablepython

import (
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testsecret"
	"testing"
)

func TestPythonEchoProjectionCountsNewlyScreenedReferences(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	const label = "synthetic projection fixture"
	ref := f.Put(t, "projection", label, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var echo secretcap.EchoScreen
	echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	scr := runEvidenceScreen{&echo, pythonevidence.TestSecretScreener{}}
	s := Service{}
	resp := ToolResponse{Stdout: label + " " + ref}
	s.screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", scr, nil)
	if resp.Stdout != ref+" "+ref || len(resp.UnresolvedPlaces) != 1 || resp.UnresolvedPlaces[0].Kind != "stdout" || resp.UnresolvedPlaces[0].Count != 2 {
		t.Fatal("final screened stream and reference count disagree")
	}
}
