package toolhost

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// approver approves each review, with edit applied to the text it shows.
type approver struct {
	hitl.CheckpointManager
	card *hitl.ContentApplyPayload
	edit func(string) string
}

func (*approver) PhaseContentReview(context.Context, string) (*PhaseContentReview, error) {
	return &PhaseContentReview{}, nil
}

func (a *approver) RequestCheckpoint(_ context.Context, req hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	a.card = req.ContentApply
	return &hitl.CheckpointResponse{CheckpointID: "review", Status: api.CheckpointStatusPending}, nil
}

func (a *approver) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	return &hitl.CheckpointResponse{CheckpointID: "review", Status: api.CheckpointStatusApproved, ContentResult: &hitl.ContentApplyResolve{
		Decision: api.ContentApplyApprove, FinalAfter: a.edit(a.card.After),
	}}, nil
}

// A managed secret that an edit of a structured file writes is hidden in the
// review and in every later reading of the file, and an approval saves the value
// itself.
func TestASecretInAnEditedDocumentStaysHiddenAndWhole(t *testing.T) {
	// No spelling changes the named parts, so one that shows up is a leak.
	const lines = "first-PartA1b2C3\nsecond-PartE5f6G7"
	const control = "head-PartU1v2\x1b\x7f\u0085\u2028'\"\\tail-PartW3x4"
	parts := []string{"PartA1b2C3", "PartE5f6G7", "PartU1v2", "PartW3x4"}
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build the matcher", err)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		var held []secretmatch.HarvestedValue
		for _, value := range []string{lines, control} {
			held = append(held, secretmatch.HarvestedValue{Name: "held", Container: "managed secret", Secret: value, RuleID: secretmatch.ManagedRuleID,
				Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch, NonDisclosable: true})
		}
		return held
	})
	review, err := settings.NewReviewStoreAt(filepath.Join(t.TempDir(), "review.yaml"))
	testutil.FailErr(t, "open the review settings", err)
	fixture := testsecret.New(t, "project", "chat", "chat")
	for path, file := range map[string]struct {
		text   string
		decode func([]byte, any) error
	}{
		"plain.yaml":  {"db:\n  key: old\n  port: 1\n", yaml.Unmarshal},
		"single.yaml": {"db:\n  key: 'old'\n  port: 1\n", yaml.Unmarshal},
		"file.toml":   {"[db]\nkey = \"old\"\nport = 1\n", toml.Unmarshal},
		"file.json":   {"{\n  \"db\": {\n    \"key\": \"old\",\n    \"port\": 1\n  }\n}\n", json.Unmarshal},
	} {
		for name, value := range map[string]string{"several lines": lines, "control characters": control} {
			for approval, edit := range map[string]func(string) string{
				"as shown": func(s string) string { return s },
				"changed":  func(s string) string { return strings.Replace(s, "1\n", "2\n", 1) },
			} {
				t.Run(path+"/"+name+"/"+approval, func(t *testing.T) {
					reference := fixture.Put(t, path+name+approval, value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
					tc := tools.ToolContext{}
					tc.Effects.Secrets = fixture.Resolve(t, map[string]any{"key": reference})
					edited, err := jq.Edit(t.Context(), jq.EditRequest{Path: path, Text: file.text, Query: ".db.key = $key", Vars: map[string]any{"key": value}})
					testutil.FailErr(t, "edit the file", err)
					exposure.Absent(t, matcher.RedactString(t.Context(), edited.Text), parts...)

					person := &approver{edit: edit}
					gate := &ContentApplyService{Mgr: person, Review: review, PhaseSrc: person}
					saved, err := gate.GateApply(t.Context(), "jq_edit", path, &file.text, edited.Text, tc)
					testutil.FailErr(t, "review the change", err)
					exposure.Absent(t, matcher.RedactString(t.Context(), person.card.After), parts...)
					if saved != edit(edited.Text) {
						t.Fatal("the approval saved another text than the reviewed one")
					}
					var doc struct{ DB struct{ Key string } }
					testutil.FailErr(t, "decode the saved file", file.decode([]byte(saved), &doc))
					if doc.DB.Key != value {
						t.Fatal("the file holds another value than the secret")
					}
				})
			}
		}
	}
}
