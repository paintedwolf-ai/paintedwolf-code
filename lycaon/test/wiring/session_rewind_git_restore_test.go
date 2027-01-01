package wiring

import (
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// A restored folder replaces the file that took its place, and the rewind puts
// the file back over the folder. Another file in the folder stops the rewind,
// which then changes nothing.
func TestRewindBringsBackTheFileAGitRestoreReplaced(t *testing.T) {
	typed := func(path string) error { return os.WriteFile(path, []byte("typed\n"), 0o600) }
	for name, tc := range map[string]struct {
		restore, ignored string
		place            func(path string) error
	}{
		"untracked":    {restore: "sub", place: typed},
		"ignored":      {restore: "sub", ignored: "/sub\n", place: typed},
		"link":         {restore: "sub", place: func(path string) error { return os.Symlink("note.txt", path) }},
		"folder below": {restore: "sub/deep", place: typed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
			var h *Harness
			var id string
			var round atomic.Int32
			h = BuildForTest(t, WithDecider(decide.Absent{}), WithLLMClient(llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
				Fallback: func(ctx context.Context, _ llmtest.Snapshot) modelcall.Completion {
					switch round.Add(1) {
					case 1:
						return askRoundToolCall("plan", "update_progress", h.ProgressUpdateArgs(t, ctx, id, "## Progress\n- [ ] restore the folder\n"))
					case 2:
						return askRoundToolCall("restore", "command", map[string]any{"command": "git restore " + tc.restore})
					case 3:
						return askRoundToolCall("progress", "update_progress", h.ProgressUpdateArgs(t, ctx, id, "## Progress\n- [x] restore the folder\n"))
					default:
						return modelcall.Completion{Content: MockCoordinatorCloseoutMarkdown("Restored the folder.", "")}
					}
				},
			})))
			ctx := h.OwnerCtx(t, t.Context())
			dir := h.ProjectDir(t, "restore")
			gittest.Init(t, dir)
			gittest.Run(t, dir, "config", "user.name", "Test")
			gittest.Run(t, dir, "config", "user.email", "test@example.com")
			testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755))
			for path, text := range map[string]string{"sub/deep/b.txt": "bee\n", "note.txt": "note\n", ".gitignore": tc.ignored} {
				testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(text), 0o600))
			}
			gittest.Run(t, dir, "add", "-A", "-f")
			gittest.Run(t, dir, "commit", "-m", "initial")
			blocker := filepath.Join(dir, "sub")
			testutil.FailErr(t, "remove folder", os.RemoveAll(blocker))
			testutil.FailErr(t, "place file", tc.place(blocker))
			before, err := os.Lstat(blocker)
			testutil.FailErr(t, "read placed file", err)
			content, err := os.ReadFile(blocker)
			testutil.FailErr(t, "read placed content", err)

			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
			testutil.FailErr(t, "create session", err)
			id = sess.ID
			h.Start(t)
			_, err = h.Sessions.Manager.Submissions.Prompt(ctx, id, "Restore the folder.")
			testutil.FailErr(t, "run prompt", err)
			messages, err := h.Store.Transcript.GetMessages(ctx, id)
			testutil.FailErr(t, "load transcript", err)
			if raw, err := os.ReadFile(filepath.Join(dir, "sub", "deep", "b.txt")); err != nil || string(raw) != "bee\n" {
				for _, message := range messages {
					if message.ToolResult != nil {
						t.Log(message.ToolResult.Content)
					}
				}
				t.Fatalf("the folder did not come back: %q, %v", raw, err)
			}

			anchor := visibleUserMessageIDs(t, messages)[0]
			WaitForSessionIdleGate(t, h, ctx, id)
			rewinds := h.Sessions.Manager.Chats.Rewinds
			own := filepath.Join(blocker, "deep", "own.txt")
			testutil.FailErr(t, "write another file", os.WriteFile(own, []byte("own\n"), 0o600))
			preview, err := rewinds.PreviewRewind(ctx, id, anchor)
			testutil.FailErr(t, "preview rewind", err)
			if len(preview.Issues) != 1 || preview.Issues[0].Path != "sub/deep/own.txt" || preview.Issues[0].Code != "destination_occupied" {
				t.Fatalf("issues = %+v, want the other file", preview.Issues)
			}
			tree := folderContents(t, dir)
			if _, err = rewinds.RewindToPrompt(ctx, uuid.NewString(), id, anchor, preview.PlanDigest); err == nil {
				t.Fatal("rewind took the other file")
			}
			if now := folderContents(t, dir); !maps.Equal(now, tree) {
				t.Fatalf("refused rewind changed the project: %v, want %v", now, tree)
			}
			if kept, err := h.Store.Transcript.GetMessages(ctx, id); err != nil || len(kept) != len(messages) {
				t.Fatalf("refused rewind left %d messages, want %d (%v)", len(kept), len(messages), err)
			}

			testutil.FailErr(t, "move the other file away", os.Rename(own, filepath.Join(dir, "own.txt")))
			_, err = rewinds.RewindToPrompt(ctx, uuid.NewString(), id, anchor, rewindDigest(t, h.Sessions.Manager, ctx, id, anchor))
			testutil.FailErr(t, "rewind", err)
			after, err := os.Lstat(blocker)
			testutil.FailErr(t, "find the replaced file", err)
			restored, err := os.ReadFile(blocker)
			testutil.FailErr(t, "read the replaced file", err)
			if after.Mode() != before.Mode() || string(restored) != string(content) {
				t.Fatalf("replaced file = %s %q, want %s %q", after.Mode(), restored, before.Mode(), content)
			}
		})
	}
}

// folderContents maps each entry outside .git to its mode and content.
func folderContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	testutil.FailErr(t, "read project", filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			return filepath.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		out[path] = info.Mode().String()
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[path] += string(raw)
		}
		return nil
	}))
	return out
}
