package briefing

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDisplayCarriesSubmittedExcerptsOnlyForSentItems(t *testing.T) {
	manifest := Manifest{ProfileID: "p", ProfileVersion: "1", SectionID: "s", Template: Template{ID: "t", Version: "1"}, Contract: OneSentence, Items: []Item{
		{Key: "sent", Role: RoleGoal, SourceKind: "message", TextForm: api.BriefingTextFormProse, Inclusion: IncludedWhole, Text: "excerpt one"},
		{Key: "gap", Role: RoleContext, SourceKind: "plan", TextForm: api.BriefingTextFormLiteral, Inclusion: Unavailable, Reason: "no revision", Text: "never sent"},
	}}
	raw, err := manifest.Display()
	testutil.FailErr(t, "display", err)
	var decoded struct {
		SectionID string `json:"section_id"`
		Items     []struct {
			Key, Text, Digest string
		} `json:"items"`
	}
	testutil.FailErr(t, "decode", json.Unmarshal(raw, &decoded))
	if decoded.SectionID != "s" || len(decoded.Items) != 2 {
		t.Fatalf("display lost structure: %s", raw)
	}
	if decoded.Items[0].Text != "excerpt one" || decoded.Items[0].Digest == "" || decoded.Items[1].Text != "" {
		t.Fatalf("display excerpts wrong: %+v", decoded.Items)
	}
	if manifest.Unavailable() != 1 || manifest.Coverage()[1].Reason != "no revision" {
		t.Fatalf("coverage %+v", manifest.Coverage())
	}
}

// Every declared text form reaches the display; an undeclared one is refused.
func TestDisplayDeclaresEveryItemsTextForm(t *testing.T) {
	forms := append(api.AllBriefingTextFormValues(), "", "rich")
	for _, form := range forms {
		manifest := Manifest{ProfileID: "p", ProfileVersion: "1", SectionID: "s", Template: Template{ID: "t", Version: "1"}, Contract: OneSentence, Items: []Item{
			{Key: "input", Role: RoleContext, SourceKind: "message", TextForm: form, Inclusion: IncludedWhole, Text: "text"},
		}}
		raw, err := manifest.Display()
		declared := slices.Contains(api.AllBriefingTextFormValues(), form)
		if (err == nil) != declared {
			t.Fatalf("form %q: declared=%v err=%v", form, declared, err)
		}
		if !declared {
			continue
		}
		var decoded struct {
			Items []struct {
				TextForm api.BriefingTextForm `json:"text_form"`
			} `json:"items"`
		}
		testutil.FailErr(t, "decode", json.Unmarshal(raw, &decoded))
		if len(decoded.Items) != 1 || decoded.Items[0].TextForm != form {
			t.Fatalf("form %q displayed as %s", form, raw)
		}
	}
}
