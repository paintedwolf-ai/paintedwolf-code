package history

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMain(m *testing.M) {
	guidancetestsetup.Install()
	os.Exit(m.Run())
}

func newCompactionManager(t *testing.T, cfg compaction.CompactionConfig) (*Service, *store.Repositories) {
	t.Helper()
	data := storetest.New(t, testdbseed.DefaultProjectID)
	workspace := sessionscope.New(data.Sessions)
	m := New(data.Sessions, data.Transcript, data.Compaction, lifecycle.New(data.Sessions), workspace, limits.New(settings.DefaultSessionLimits(), workspace), nil, func(context.Context, *api.Session) bool { return false })
	m.SetDataDir(t.TempDir())
	m.SetCompactor(compaction.NewSimpleCompactor(cfg, llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "Continue from compacted context."}))
	t.Cleanup(func() { _ = m.Runner.WaitContext(context.Background()) })
	return m, data
}
func appliedView(t *testing.T, m *Service, sessionStore Sessions, transcriptStore Transcript, compactionStore Compaction, id string) []api.Message {
	t.Helper()
	ctx := context.Background()
	sess, err := sessionStore.Get(ctx, id)
	testutil.FailErr(t, "get session", err)
	rows, err := transcriptStore.GetMessages(ctx, id)
	testutil.FailErr(t, "get messages", err)
	return m.ApplyView(ctx, sess, rows)
}

// waitForBaseline waits for the scheduled passes, not for the synthesis they start.
func waitForBaseline(t *testing.T, r *Runner) {
	t.Helper()
	testutil.FailErr(t, "wait for baseline compaction", r.work.Wait(t.Context()))
}
