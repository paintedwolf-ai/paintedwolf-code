package readerseam

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/wiring"
)

// The catalog in the prompt offers a project's skill while the reader has what
// the skill declares it needs.
func TestReusedSessionDropsProjectSkillWithItsDatabase(t *testing.T) {
	const about = "recall-what-was-said"
	mock := &requests{}
	// Without a decision engine the prompt lists the whole catalog.
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock), wiring.WithDecider(decide.Absent{}))
	h.Start(t)
	ctx := context.Background()
	dir := t.TempDir()
	folder := filepath.Join(dir, skills.ProjectSkillDirs()[0], about)
	contractcheck.FailErr(t, "create the skill's folder", os.MkdirAll(folder, 0o700))
	contractcheck.FailErr(t, "write the skill", os.WriteFile(filepath.Join(folder, "SKILL.md"),
		[]byte("---\nname: "+about+"\ndescription: Recall it.\nmetadata:\n  paintedwolf.any_of_relations: messages\n---\n\nQuery the messages.\n"), 0o600))
	gittest.InitCommit(t, dir, "fixture")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, dir)
	contractcheck.FailErr(t, "create session", err)
	for _, readable := range []bool{true, false} {
		if !readable {
			contractcheck.FailErr(t, "close database views", h.Sessions.Manager.Workspace.CloseDatabases())
		}
		_, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Inspect current state")
		contractcheck.FailErr(t, "prompt", err)
		mock.mu.Lock()
		last := mock.coordinator[len(mock.coordinator)-1]
		mock.mu.Unlock()
		if strings.Contains(last.SystemPrompt(), about) != readable || strings.Contains(last.SystemPrompt(), "records.db") != readable {
			t.Errorf("messages readable = %t: the skill about them is listed = %t", readable, !readable)
		}
	}
}
