package commands

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonHeaderValidationSharesReferenceGrammar(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	ref := secretmatch.ReferenceToken("abcd0000-0000-4000-8000-000000000001")
	type row struct {
		Name      string
		Reference bool
	}
	var cases []row
	for _, name := range []string{ref, "x-" + ref + "-more", ref + ref, strings.ToUpper(ref), strings.Replace(ref, "abcd", "abcg", 1), strings.Replace(ref, "abcd", "abc", 1), ref[1:], ref[:len(ref)-1], strings.Replace(ref, "-", "_", 1)} {
		cases = append(cases, row{name, secretmatch.ContainsReferenceToken(name)})
	}
	wire, err := json.Marshal(cases)
	testutil.FailErr(t, "encode header grammar fixtures", err)
	const code = `import json,requests,sys
for item in json.loads(sys.argv[1]):
    try:
        requests.models.check_header_validity((item["Name"],"value"))
        accepted=True
    except requests.exceptions.InvalidHeader:
        accepted=False
    assert accepted == item["Reference"]
print("grammar-checked")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{string(wire)}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check header validation")
	result := lastPythonResponse(t, run)
	if !result.CleanCompletion || !strings.Contains(result.Stdout, "grammar-checked") {
		t.Fatal("guest header validator disagreed with the host reference grammar")
	}
}
