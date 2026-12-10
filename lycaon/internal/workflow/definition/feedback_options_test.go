package definition_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// A reject option loads exactly when it names a declared option of a choice
// prompt, and a loaded declaration survives a marshal round trip.
func TestRejectOptionsMustNameDeclaredOptions(t *testing.T) {
	options := []string{"first", "second", "third"}
	type entry struct {
		value    string
		declared string
	}
	var entries []entry
	for _, o := range options {
		entries = append(entries, entry{o, o}, entry{" " + strings.ToUpper(o) + " ", o})
	}
	entries = append(entries, entry{value: strings.Join(options, "+")})
	for _, responseType := range []api.FeedbackResponseType{api.FeedbackResponseText, api.FeedbackResponseSingleChoice, api.FeedbackResponseMultiChoice} {
		for _, e := range entries {
			block := "    on_enter:\n      request_user_feedback:\n        prompt: Pick one\n        response_type: " + string(responseType) + "\n"
			if responseType.IsChoice() {
				block += "        options: [" + strings.Join(options, ", ") + "]\n"
			}
			block += "        reject_options: [\"" + e.value + "\"]\n"
			raw := []byte("id: rejects\nversion: 1.0.0\nphases:\n  - id: x\n    activity_label: Test phase\n" + block)
			m, err := workflowdef.ParseManifestYAML(raw)
			wantLoad := responseType.IsChoice() && e.declared != ""
			if (err == nil) != wantLoad {
				t.Fatalf("%s reject_options %q: err = %v, want load %v", responseType, e.value, err, wantLoad)
			}
			if !wantLoad {
				continue
			}
			marshalled, err := workflowdef.MarshalManifestYAML(m)
			testutil.FailErr(t, "MarshalManifestYAML", err)
			again, err := workflowdef.ParseManifestYAML([]byte(marshalled))
			testutil.FailErr(t, "ParseManifestYAML round trip", err)
			phase, _ := again.PhaseByID("x")
			for _, o := range options {
				rejects := phase.OnEnter.RequestUserFeedback.RejectsAnswer([]string{o})
				if rejects != (o == e.declared) {
					t.Fatalf("%s reject_options %q: answer %q rejects = %v", responseType, e.value, o, rejects)
				}
			}
			if phase.OnEnter.RequestUserFeedback.RejectsAnswer(slices.Clone(options)) {
				t.Fatalf("%s reject_options %q: several choices reject", responseType, e.value)
			}
		}
	}
}
