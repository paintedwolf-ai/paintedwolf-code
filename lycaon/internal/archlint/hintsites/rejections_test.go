package hintsites_test

import (
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/hintsites"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRejectionSourcesFollowForwardingBoundaries(t *testing.T) {
	i := hintsites.New()
	i.TrackRejections()
	for name, src := range map[string]string{
		"isolation/registry": `package isolation
 var outcomes=[...]Outcome{{"STOP",DispositionRetry},{"OBSERVE",DispositionObservation}}
 var ignored=[]Outcome{{"IGNORED",DispositionHumanDecision}}
 func shadow(){var outcomes=[]Outcome{{"LOCAL",DispositionControlPlane}};_=outcomes}`,
		"scratchexport/classify": `package scratchexport
 func ErrorCode(err error)string{
  replay:=func()string{return "NESTED"}
  _=replay
  return "ACTUAL"
 }`,
		"handler/handlers": `package handler
 import t "github.com/lycaon/lycaon/internal/toolrejection"
 var reasons=map[int]string{0:"STATE_BUSY",1:"STATE_MISSING"}
 var data=map[string]string{"LEGACY":"LEGACY_REASON"}
 func issue(status int)error{
  if code,ok:=reasons[status];ok{return &t.ToolReject{Code:code}}
  return t.RejectInvalidArguments("BAD_REQUEST",map[string]any{"reason":"WRONG_SLOT"})
 }
 func history()string{return data["LEGACY"]}
 `,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		testutil.FailErr(t, "parse "+name, err)
		i.File("internal/"+name+".go", f)
	}
	live := []string{"STOP", "ACTUAL", "STATE_BUSY", "STATE_MISSING", "BAD_REQUEST"}
	passive := []string{"IGNORED", "LEGACY", "LEGACY_REASON", "LOCAL", "NESTED", "OBSERVE", "WRONG_SLOT"}
	if got := i.MissingRejections(append(live, passive...)); !slices.Equal(got, passive) {
		t.Fatalf("missing %v, want %v", got, passive)
	}
}
