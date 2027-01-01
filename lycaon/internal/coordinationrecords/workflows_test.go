package coordinationrecords_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/internal/workflow/drafts/draftstest"
)

func TestWorkflowsRelationUsesResolverScopeAsSingleSource(t *testing.T) {
	projectDir := t.TempDir()
	projectWorkflowDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "project-flow")
	testutil.FailErr(t, "mkdir project workflow", os.MkdirAll(projectWorkflowDir, 0o755))
	projectYAML := `id: project-flow
version: 1.0.0
name: Project Flow
request:
  question: Run project flow?
phases:
  - id: step
    activity_label: Run
    terminal: true
`
	testutil.FailErr(t, "write project workflow", os.WriteFile(filepath.Join(projectWorkflowDir, "workflow.yaml"), []byte(projectYAML), 0o644))

	const sessionID = "sess-workflows-origin"
	store := draftstest.NewStore(t, sessionID, "another-chat")
	composedYAML := `id: chat-flow
version: 1.0.0
name: Chat Flow
request:
  question: Run chat flow?
phases:
  - id: step
    activity_label: Run
    terminal: true
`
	testutil.FailErr(t, "upsert composed workflow", store.Upsert(t.Context(), sessionID, []byte(composedYAML), workflowdrafts.Coordinator, nil))

	testutil.FailErr(t, "compose in another chat", store.Upsert(t.Context(), "another-chat", []byte(strings.Replace(composedYAML, "chat-flow", "other-flow", 1)), workflowdrafts.Coordinator, nil))

	resolver := workflowcatalog.Resolver{
		SessionStore:       store,
		ProjectTierApplies: func(context.Context, string) bool { return true },
	}
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, coordinationrecords.Deps{
		SessionID:        sessionID,
		ActiveRootPath:   projectDir,
		WorkflowResolver: &resolver,
	})

	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "composed appears once with composed source", SQL: "SELECT source || '|' || id FROM workflows WHERE id = 'chat-flow'", Rows: 1, First: "composed|chat-flow"},
		{State: "another chat's composition stays there", SQL: "SELECT COUNT(*) FROM workflows WHERE id = 'other-flow'", Rows: 1, First: "0"},
		{State: "project appears once with project source", SQL: "SELECT source || '|' || id FROM workflows WHERE id = 'project-flow'", Rows: 1, First: "project|project-flow"},
		{State: "bundled excludes composed and project", SQL: "SELECT COUNT(*) FROM workflows WHERE source = 'bundled' AND id IN ('chat-flow', 'project-flow')", Rows: 1, First: "0"},
		{State: "bundled query returns bundled workflows", SQL: "SELECT source || '|' || id FROM workflows WHERE source = 'bundled' AND id = 'plan'", Rows: 1, First: "bundled|plan"},
	})

	brokenDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "broken-flow")
	testutil.FailErr(t, "mkdir broken workflow", os.MkdirAll(brokenDir, 0o755))
	testutil.FailErr(t, "write invalid project workflow", os.WriteFile(filepath.Join(brokenDir, "workflow.yaml"), []byte("id: ["), 0o644))

	recordtest.CheckAnswers(t, readers, true, []recordtest.Answer{
		{State: "excluded project workflow reports unreadable gap", SQL: "SELECT source || '|' || id FROM workflows WHERE id = 'project-flow'", Rows: 1, First: "project|project-flow", Lacks: recordrelations.ReasonUnreadable},
	})
}
