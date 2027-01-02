package wiring

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Rewind has to leave the session's live state agreeing with its transcript. A
// stale batch phase, a queued next-turn prompt, or a leftover kick would all act
// on a timeline the user just deleted — silently, and in the coordinator's
// favour rather than the user's.

func TestRewindResetsCoordinatorBatchAtTheNewBoundary(t *testing.T) {
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "first ask", FollowUpText: MockCoordinatorCloseoutMarkdown("Did the first ask.", "")},
		{Pattern: "second ask", FollowUpText: MockCoordinatorCloseoutMarkdown("Did the second ask.", "")},
	}})
	h := BuildForTest(t, WithLLMClient(mock))
	h.Start(t)

	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, projectDir)

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, projectDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "first ask"); err != nil {
		testutil.FailErr(t, "first prompt", err)
	}
	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "second ask"); err != nil {
		testutil.FailErr(t, "second prompt", err)
	}

	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	anchors := visibleUserMessageIDs(t, msgs)
	if len(anchors) != 2 {
		t.Fatalf("visible user messages = %d, want 2", len(anchors))
	}

	seqBefore := implementBatchSeq(t, h, ctx, sess.ID)
	WaitForSessionIdleGate(t, h, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), sess.ID, anchors[1], rewindDigest(t, h.Sessions.Manager, ctx, sess.ID, anchors[1])); err != nil {
		testutil.FailErr(t, "rewind to the second ask", err)
	}

	state := implementState(t, h, ctx, sess.ID)
	if state.BatchPhase != "pre_dispatch" {
		t.Fatalf("batch_phase = %q, want pre_dispatch at the new boundary", state.BatchPhase)
	}
	// The bumped sequence is what fences kicks queued under the old batch: a
	// stale-seq kick is dropped rather than rendered against a removed boundary.
	if state.BatchSeq <= seqBefore {
		t.Fatalf("batch_seq = %d, want > %d so stale kicks are fenced", state.BatchSeq, seqBefore)
	}
}

// Rewinding to the first ask must leave an empty transcript and a checkpoint
// store with nothing left to restore from — the suffix anchors are invalid.
func TestRewindToFirstAskDropsSuffixCheckpoints(t *testing.T) {
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: "first ask", FollowUpText: MockCoordinatorCloseoutMarkdown("Did the first ask.", "")},
		{Pattern: "second ask", FollowUpText: MockCoordinatorCloseoutMarkdown("Did the second ask.", "")},
	}})
	h := BuildForTest(t, WithLLMClient(mock))
	h.Start(t)

	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, projectDir)

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, projectDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)

	for _, prompt := range []string{"first ask", "second ask"} {
		if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, prompt); err != nil {
			testutil.FailErr(t, "prompt "+prompt, err)
		}
	}
	msgs, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	anchors := visibleUserMessageIDs(t, msgs)
	if len(anchors) != 2 {
		t.Fatalf("visible user messages = %d, want 2", len(anchors))
	}
	for _, anchorID := range anchors {
		readCheckpointManifest(t, h.testDir, projectDir, sess.ID, anchorID, h.Store.Checkpoints)
	}
	WaitForSessionIdleGate(t, h, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), sess.ID, anchors[0], rewindDigest(t, h.Sessions.Manager, ctx, sess.ID, anchors[0])); err != nil {
		testutil.FailErr(t, "rewind to the first ask", err)
	}

	after, err := h.Store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages after rewind", err)
	if len(visibleUserMessageIDs(t, after)) != 0 {
		t.Fatalf("visible asks remain after rewinding to the first one: %d", len(visibleUserMessageIDs(t, after)))
	}

	checkpoints := sessioncheckpoint.New(h.testDir, projectDir, h.Store.Checkpoints)
	for _, anchorID := range anchors {
		if _, err := checkpoints.Load(ctx, sess.ID, anchorID); !errors.Is(err, checkpointrefs.ErrMissing) {
			t.Fatalf("checkpoint for rewound anchor %s: err = %v, want ErrMissing", anchorID, err)
		}
	}
}

func implementState(t *testing.T, h *Harness, ctx context.Context, sessionID string) surface.ImplementSessionState {
	t.Helper()
	sess, err := h.Store.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "get session", err)
	return h.Sessions.Manager.Workers.State.ForSession(ctx, sess)
}

func implementBatchSeq(t *testing.T, h *Harness, ctx context.Context, sessionID string) int {
	t.Helper()
	return implementState(t, h, ctx, sessionID).BatchSeq
}

// A session that dispatched a worker, then rewound past the dispatch. The idle
// gate means no worker is running at rewind time, so what matters is what a
// finished dispatch left behind — touch-ledger rows and a transcript the
// coordinator reads pending-overlay state out of.
func TestRewindPastAWorkerDispatchLeavesNoGhostState(t *testing.T) {
	h := BuildForTest(t)
	h.Start(t)
	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	WriteTestProjectApprovalsAllowWrite(t, projectDir)

	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, projectDir)
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)

	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "first ask")
	testutil.FailErr(t, "prompt", err)
	anchor := visibleUserMessageIDs(t, mustMessages(t, h, ctx, sess.ID))[0]
	// Finish the real prompt before adding the synthetic dispatch to its history.
	WaitForSessionIdleGate(t, h, ctx, sess.ID)

	jobID, err := h.Workers.Queue.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       sess.ProjectID,
		WorkspacePath:   projectDir,
		AgentType:       "implementer",
		Prompt:          "do a leg",
		Brief:           "fixture",
		Status:          api.WorkerStatusComplete,
	})
	testutil.FailErr(t, "enqueue worker", err)
	_, err = h.DB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', '2026-05-01T00:00:00Z')`, "result-"+jobID, jobID)
	testutil.FailErr(t, "seed completed fixture worker result", err)
	// A terminal worker still belongs to the live cycle until its outcome is acknowledged.
	testutil.FailErr(t, "acknowledge completed fixture worker", h.Workers.Queue.MarkOutcomeDelivered(ctx, jobID))
	touches := h.Sessions.Manager.Workers.Workspaces.Touches
	touches.RecordTouch(jobID, layeredfs.QualifiedPath{Rel: "src/leg.go"}, nil, "")
	if len(h.Sessions.Manager.Workers.Workspaces.Touches.Paths(jobID)) == 0 {
		t.Fatal("touch-ledger setup failed")
	}
	WaitForSessionIdleGate(t, h, ctx, sess.ID)

	if _, err := h.Sessions.Manager.Chats.Rewinds.RewindToPrompt(ctx, uuid.NewString(), sess.ID, anchor, rewindDigest(t, h.Sessions.Manager, ctx, sess.ID, anchor)); err != nil {
		testutil.FailErr(t, "rewind past the dispatch", err)
	}

	if paths := h.Sessions.Manager.Workers.Workspaces.Touches.Paths(jobID); len(paths) != 0 {
		t.Fatalf("touch ledger still holds %v for a job whose dispatch was rewound", paths)
	}
	state := implementState(t, h, ctx, sess.ID)
	if len(state.PendingOverlayIDs) != 0 {
		t.Fatalf("overlays still pending after rewind: %v", state.PendingOverlayIDs)
	}
	if state.BatchPhase != "pre_dispatch" {
		t.Fatalf("batch_phase = %q, want pre_dispatch", state.BatchPhase)
	}
}

func mustMessages(t *testing.T, h *Harness, ctx context.Context, sessionID string) []api.Message {
	t.Helper()
	msgs, err := h.Store.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "get messages", err)
	return msgs
}

func rewindDigest(t *testing.T, mgr *session.Host, ctx context.Context, sessionID, anchor string) string {
	t.Helper()
	preview, err := mgr.Chats.Rewinds.PreviewRewind(ctx, sessionID, anchor)
	testutil.FailErr(t, "preview rewind", err)
	if len(preview.Issues) > 0 {
		t.Fatalf("rewind issues: %+v", preview.Issues)
	}
	return preview.PlanDigest
}

// A restored folder replaces the file that took its place, and the rewind puts
// the file back over the folder. Another file in the folder stops the rewind,
// which then changes nothing.
func TestRewindBringsBackTheFileAGitRestoreReplaced(t *testing.T) {
	typed := func(path string) error { return os.WriteFile(path, []byte("typed\n"), 0o600) }
	for name, tc := range map[string]struct {
		restore string
		place   func(path string) error
		ignored bool
	}{
		"untracked":    {restore: "sub", place: typed},
		"ignored":      {restore: "sub", place: typed, ignored: true},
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
						return askRoundToolCall("plan", "command", h.PlanCommand(t, ctx, id, "## Progress\n- [ ] restore the folder\n"))
					case 2:
						return askRoundToolCall("restore", "command", map[string]any{"command": "git restore " + tc.restore})
					case 3:
						return askRoundToolCall("progress", "command", h.PlanCommand(t, ctx, id, "## Progress\n- [x] restore the folder\n"))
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
			for path, text := range map[string]string{"sub/deep/b.txt": "bee\n", "note.txt": "note\n"} {
				testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(dir, path), []byte(text), 0o600))
			}
			gittest.Run(t, dir, "add", "-A", "-f")
			gittest.Run(t, dir, "commit", "-m", "initial")
			blocker := filepath.Join(dir, "sub")
			testutil.FailErr(t, "remove folder", os.RemoveAll(blocker))
			testutil.FailErr(t, "place file", tc.place(blocker))
			if tc.ignored {
				testutil.FailErr(t, "create exclude folder", os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755))
				testutil.FailErr(t, "ignore file", os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("/sub\n"), 0o600))
			}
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
