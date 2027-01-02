package editordoc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEditorSaveAndAgentEditReportRemainderWhenLastUnlinkFails(t *testing.T) {
	restore := fseffect.InjectAsideUnlinkFailureForTest()
	t.Cleanup(restore)

	f := newAgentFixture(t, map[string]string{
		"person.txt": "before person\n",
		"agent.txt":  "before agent\n",
	})

	// 1. Person's save in the editor carries SaveRemainder on the saved Document.
	doc, err := f.service.Open(t.Context(), f.project, "person.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open person.txt", err)
	doc, err = f.service.ReplaceSnapshot(t.Context(), doc.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
		Content:         "after person\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "edit person.txt", err)

	saved, err := f.service.Save(t.Context(), f.project, doc.ID, "window", uuid.NewString(), "", 0, doc.Revision)
	testutil.FailErr(t, "save person.txt", err)
	if f.disk(t, "person.txt") != "after person\n" {
		t.Fatalf("person.txt on disk = %q, want %q", f.disk(t, "person.txt"), "after person\n")
	}
	if saved.SaveRemainder == "" || !strings.Contains(filepath.Base(saved.SaveRemainder), ".paintedwolf-remove-") {
		t.Fatalf("saved.SaveRemainder = %q, want .paintedwolf-remove-... path", saved.SaveRemainder)
	}
	asideRaw, err := os.ReadFile(saved.SaveRemainder)
	testutil.FailErr(t, "read person remainder", err)
	if string(asideRaw) != "before person\n" {
		t.Fatalf("person remainder content = %q, want %q", string(asideRaw), "before person\n")
	}

	// 2. Agent's edit through the shared editor document carries Remainder on AgentEditResult.
	agentDoc, err := f.service.Open(t.Context(), f.project, "agent.txt", f.rootID, "", "window", nil)
	testutil.FailErr(t, "open agent.txt", err)
	res, err := f.service.ApplyAgentEdit(t.Context(), agentEdit(agentDoc, "after agent\n"))
	testutil.FailErr(t, "ApplyAgentEdit", err)
	if !res.Saved {
		t.Fatalf("expected agent edit to be saved, got PublicationError=%v", res.PublicationError)
	}
	if f.disk(t, "agent.txt") != "after agent\n" {
		t.Fatalf("agent.txt on disk = %q, want %q", f.disk(t, "agent.txt"), "after agent\n")
	}
	if res.Remainder == "" || !strings.Contains(filepath.Base(res.Remainder), ".paintedwolf-remove-") {
		t.Fatalf("res.Remainder = %q, want .paintedwolf-remove-... path", res.Remainder)
	}
	agentAside, err := os.ReadFile(res.Remainder)
	testutil.FailErr(t, "read agent remainder", err)
	if string(agentAside) != "before agent\n" {
		t.Fatalf("agent remainder content = %q, want %q", string(agentAside), "before agent\n")
	}
}
