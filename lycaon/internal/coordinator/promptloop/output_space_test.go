package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/ingestion"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// publishedViews passes results on to the session's space and notes each file.
type publishedViews struct {
	*outputviews.Manager
	made []outputviews.View
}

func (p *publishedViews) Publish(ctx context.Context, req outputviews.PublishRequest) (outputviews.View, error) {
	view, err := p.Manager.Publish(ctx, req)
	if err == nil && !slices.ContainsFunc(p.made, func(old outputviews.View) bool { return old.RelPath == view.RelPath }) {
		p.made = append(p.made, view)
	}
	return view, err
}

// An ordinary session keeps working however much its tools return: every large
// result gets its file, the oldest files make room, and what the messages hold
// never keeps a file's text from going.
func TestLargeOutputOfEveryToolReplacesTheOldest(t *testing.T) {
	ctx := t.Context()
	ids, err := toolstest.ParseCatalogToolIDs()
	testutil.FailErr(t, "read the tool catalog", err)
	loader, err := oar.NewLoader(filepath.Join(testutil.CheckoutRoot(t), "schemas"))
	testutil.FailErr(t, "create loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)

	type result struct {
		tool, content string
		limit         int
	}
	var results []result
	var total, largest int
	for _, limit := range []int{8 << 10, 1500, 1000} {
		for _, tool := range ids {
			size := 2 * limit
			if tooloutput.IsOverlayPromoteTool(tool) {
				size = tooloutput.OverlayToolResultMaxBytes(limit) + 1
			}
			for _, shape := range []string{"text", "json", "diff"} {
				text := strings.Repeat(fmt.Sprintf("%s %s %d\n", tool, shape, limit), size/8)[:size]
				switch shape {
				case "json":
					raw, err := json.Marshal(map[string]any{"state": "completed", "status": 0, "stdout": text})
					testutil.FailErr(t, "encode result", err)
					text = string(raw)
				case "diff":
					if tool != "git_diff" {
						continue
					}
					text, err = git.MarshalDiffToolResponse(git.DiffToolResponse{MaxBytes: size / 2, Files: []git.DiffToolEntry{{Path: "a.go", Diff: text}}, FilesTotal: 1})
					testutil.FailErr(t, "encode diff", err)
				}
				results = append(results, result{tool, text, limit})
				total += len(text)
				largest = max(largest, len(text))
			}
		}
	}
	space := total / 3
	if space < 4*largest {
		t.Fatalf("test setup: a space of %d bytes for results of up to %d", space, largest)
	}

	dataDir := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, dataDir)
	sessions := store.NewSQL(database)
	sessions.SetDataDir(dataDir)
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	folders, err := scratch.New(dataDir).Ensure(sess.ID)
	testutil.FailErr(t, "create session folders", err)
	views := &publishedViews{Manager: outputviews.New(database, dataDir, int64(space), sessions)}

	var limit, handles int
	deps := StoreDeps(sessions)
	deps.Context.Limits = func(context.Context, *api.Session) settings.SessionLimits {
		return settings.SessionLimits{MaxToolResultBytes: limit}
	}
	deps.Closeout = CloseoutDeps{HintConfig: loadCoordinatorTestHintConfig(t), HintNextSteps: tools.HintNextStepsResolver(rules)}
	deps.Tools.DataDir, deps.Tools.OutputViews = dataDir, views
	deps.Tools.CommitEvidenceToolResult = func(_ context.Context, _ string, _ *api.Session, _ string, _ map[string]any, content, _ string) (string, string, error) {
		handles++
		handle := fmt.Sprintf("command#%d", handles)
		return handle, guidance.PrependHandleTag(content, handle), nil
	}
	loop := NewPromptLoopForTest(deps)
	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command", "recall"}).WithPrograms(func(string) bool { return true }))

	storedDir := filepath.Join(project.HostDataDir(dataDir, sess.ProjectID), tooloutput.ToolOutputSpillDir)
	storedTexts := func() []string {
		entries, err := os.ReadDir(storedDir)
		testutil.FailErr(t, "list stored texts", err)
		var texts []string
		for _, entry := range entries {
			texts = append(texts, tooloutput.ToolOutputSpillDir+"/"+entry.Name())
		}
		return texts
	}
	var lastStored time.Time
	recent := 0
	for i, result := range results {
		limit = result.limit
		call := api.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: result.tool, Args: map[string]any{}}
		assistant := api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{call}}
		testutil.FailErr(t, "append model step", sessions.Transcript.AppendMessages(ctx, sess.ID, assistant))
		if i > 0 {
			// Past the time in which a text that nothing names yet is left alone.
			settled := time.Now().Add(-time.Hour)
			for _, text := range storedTexts() {
				testutil.FailErr(t, "age "+text, os.Chtimes(filepath.Join(storedDir, filepath.Base(text)), settled, settled))
			}
		}

		origin := api.MessageOriginTool
		if ingestion.IsRetrievalTool(result.tool) {
			origin = api.MessageOriginRetrieval
		}
		toolCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID}, Invocation: tools.Invocation{ID: uuid.NewString()},
			Host: tools.InvocationHost{SessionOutputDir: folders.Output},
		}
		run := toolInvocation{invoked: true, content: result.content, facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted}}
		before := len(views.made)
		out := toolCallOutcome{toolName: result.tool, toolArgs: call.Args}
		if refused, ok := loop.Batch.fitToolOutputToProjectedWire(ctx, sess, sess.ID, call, assistant.ID, origin, toolCtx, &run); ok {
			out.toolMsg = refused.toolMsg
		} else {
			out.toolMsg = loop.Tools.composeToolResultMessage(ctx, sess, sess.ID, call, assistant.ID, origin, &run)
			out.outputBanner, out.spill, out.handleEligible = run.outputBanner, run.spill, true
		}
		_, err := loop.Batch.persistClassifiedToolOutcome(ctx, sess.ID, sess, nil, out, &lastStored, &promptLoopTurnState{})
		testutil.FailErr(t, "store the result of "+result.tool, err)

		if len(views.made) != before+1 {
			t.Fatalf("%s, %d of %d bytes: %d files for one result", result.tool, limit, len(result.content), len(views.made)-before)
		}
		recent = before
		if _, err := os.Stat(filepath.Join(folders.Output, views.made[before].RelPath)); err != nil {
			t.Fatalf("%s, %d of %d bytes: new result has no file: %v", result.tool, limit, len(result.content), err)
		}
		var named int
		testutil.FailErr(t, "count messages that name the file's text", database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM message_spill_refs WHERE rel_path = ?`, views.made[before].BlobRelPath).Scan(&named))
		if named != 0 {
			t.Errorf("%s, %d of %d bytes: the message keeps the text of its own file", result.tool, limit, len(result.content))
		}
	}

	var kept int64
	oldest := len(views.made)
	for i, view := range views.made {
		err := views.VerifyAndRepairView(ctx, sess.ID, folders.Output, view.RelPath)
		var gone *outputviews.GoneOutputError
		switch {
		case err == nil:
			oldest = min(oldest, i)
			kept += view.RetainedBytes
		case !errors.As(err, &gone) || !gone.Released:
			t.Fatalf("read result %d of %d: %v", i, len(views.made), err)
		case i > oldest:
			t.Errorf("result %d went before the older result %d", i, oldest)
		}
	}
	if oldest == 0 || oldest >= recent-1 || kept > int64(space) {
		t.Fatalf("%d of %d results kept, %d bytes of %d", len(views.made)-oldest, len(views.made), kept, space)
	}

	rows, err := database.QueryContext(ctx, `
		SELECT blob_rel_path FROM session_output_views WHERE state IN ('pending', 'present')
		UNION SELECT rel_path FROM message_spill_refs`)
	testutil.FailErr(t, "list named texts", err)
	defer func() { _ = rows.Close() }()
	var wanted []string
	for rows.Next() {
		var text string
		testutil.FailErr(t, "scan named text", rows.Scan(&text))
		wanted = append(wanted, text)
	}
	testutil.FailErr(t, "read named texts", rows.Err())
	slices.Sort(wanted)
	if stored := storedTexts(); !slices.Equal(stored, wanted) {
		t.Fatalf("%d texts on disk, %d named by a file or a message", len(stored), len(wanted))
	}
}
