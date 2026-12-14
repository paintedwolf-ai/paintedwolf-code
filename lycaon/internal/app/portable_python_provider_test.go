package app

import (
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/toolschema"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestPortablePythonCoordinatorProgramSchemas(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "program-schema-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	client := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".*", Text: "Ready."}}}))
	cfg.TestLLMClient = client
	cfg.TestDecider = &decidetest.Fake{}
	appInst, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build command surface", err)
	t.Cleanup(func() { _ = appInst.Close() })
	testdbseed.InsertProjectRootWithID(t, appInst.DB, testdbseed.DefaultProjectID, "command-project-folder", t.TempDir())
	sess, err := appInst.Sessions.Manager.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create project session", err)
	_, err = appInst.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Summarize repository layout.")
	testutil.FailErr(t, "submit coordinator request", err)

	commandOffered := false
	for _, req := range client.AllRequests() {
		if req.Composition != modelcall.CompositionConversation {
			continue
		}
		for _, tool := range req.Tools {
			switch tool.Name {
			case "python":
				t.Error("coordinator exposed a standalone Python tool")
			case "command", "verify":
				commandOffered = commandOffered || tool.Name == "command"
				if !toolschema.SchemaAcceptsField(tool.ArgsSchema, "command") || !toolschema.SchemaAcceptsEnumValue(tool.ArgsSchema, "python_runtime", "bundled") {
					t.Errorf("provider cannot select bundled Python through %s", tool.Name)
				}
			}
		}
	}
	if !commandOffered {
		t.Fatal("no coordinator request offered command")
	}
}
