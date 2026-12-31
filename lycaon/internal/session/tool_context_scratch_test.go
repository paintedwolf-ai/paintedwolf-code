package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
	_ "modernc.org/sqlite"
)

type scratchFixture struct {
	mgr     *Host
	store   *store.Repositories
	folders *scratch.Folders
	state   string
	root    *api.Session
	worker  *api.Session
	dir     func(sessionID string) string
}

func newScratchFixture(t *testing.T) scratchFixture {
	t.Helper()
	ctx := t.Context()
	stateRoot := t.TempDir()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessions, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	folders := scratch.New(stateRoot)
	folders.BindNames(sessions.Sessions)
	mgr.SetScratchFolders(folders)
	root, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	worker, err := sessions.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker session", err)
	canonicalRoot := fspath.CanonicalPath(stateRoot)
	return scratchFixture{
		mgr: mgr, store: sessions, folders: folders, state: canonicalRoot, root: root, worker: worker,
		dir: func(id string) string {
			name, found, err := sessions.Sessions.NameFor(ctx, id)
			testutil.FailErr(t, "read scratch folder name", err)
			if !found || len(name) != enginepaths.ScratchNameLength {
				t.Fatalf("invalid durable scratch name for %q: %q", id, name)
			}
			return filepath.Join(canonicalRoot, "scratch", name)
		},
	}
}

func (f scratchFixture) toolContext(t *testing.T, sess *api.Session) tools.ToolContext {
	t.Helper()
	tctx, err := f.mgr.ToolContext.Build(t.Context(), sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
	testutil.FailErr(t, "build tool context", err)
	return tctx
}

func TestEverySessionGetsItsOwnScratchFolder(t *testing.T) {
	f := newScratchFixture(t)

	rootCtx := f.toolContext(t, f.root)
	workerCtx := f.toolContext(t, f.worker)
	if rootCtx.Host.SessionScratchDir != f.dir(f.root.ID) {
		t.Fatalf("coordinator scratch = %q, want %q", rootCtx.Host.SessionScratchDir, f.dir(f.root.ID))
	}
	if workerCtx.Host.SessionScratchDir != f.dir(f.worker.ID) {
		t.Fatalf("worker scratch = %q, want its own sibling folder %q", workerCtx.Host.SessionScratchDir, f.dir(f.worker.ID))
	}
	for _, item := range []struct{ id, output string }{{f.root.ID, rootCtx.Host.SessionOutputDir}, {f.worker.ID, workerCtx.Host.SessionOutputDir}} {
		scratchDir := f.dir(item.id)
		want := enginepaths.SessionOutputUnder(filepath.Dir(filepath.Dir(scratchDir)), filepath.Base(scratchDir))
		if item.output != want {
			t.Fatalf("session output=%q want=%q", item.output, want)
		}
	}
	for _, dir := range []string{rootCtx.Host.SessionScratchDir, workerCtx.Host.SessionScratchDir, rootCtx.Host.SessionOutputDir, workerCtx.Host.SessionOutputDir} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("scratch folder %q was not prepared: %v", dir, err)
		}
	}
}

func TestToolContextRefusesLinkedScratchRoot(t *testing.T) {
	f := newScratchFixture(t)
	scratchRoot := filepath.Dir(f.dir(f.root.ID))
	target := t.TempDir()
	testutil.FailErr(t, "plant link", os.Symlink(target, scratchRoot))

	tc, err := f.mgr.ToolContext.Build(t.Context(), f.root, toolprofiles.DefaultToolProfileID, inject.Machine{})
	if !errors.Is(err, fseffect.ErrSymlink) {
		t.Fatalf("build through linked scratch root: %v", err)
	}
	if tc.Host.SessionScratchDir != "" || tc.Host.SessionOutputDir != "" {
		t.Fatalf("capabilities prepared through a linked root: %+v", tc.Host)
	}
	entries, err := os.ReadDir(target)
	testutil.FailErr(t, "read link target", err)
	if len(entries) != 0 {
		t.Fatalf("scratch setup wrote through the link: %v", entries)
	}
}

type chatScratch struct {
	id, scratch, database string
}

func (f scratchFixture) unrelatedChat(t *testing.T) *api.Session {
	t.Helper()
	other, err := f.store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create unrelated session", err)
	return other
}

func (f scratchFixture) saveChatScratch(t *testing.T, sess *api.Session) chatScratch {
	t.Helper()
	dir := f.toolContext(t, sess).Host.SessionScratchDir
	name, err := f.folders.SessionName(t.Context(), sess.ID)
	testutil.FailErr(t, "resolve session name", err)
	testutil.FailErr(t, "create database directory", f.folders.CreateDatabase(name))
	database, err := f.folders.DatabasePath(name)
	testutil.FailErr(t, "locate database directory", err)
	db, err := sql.Open("sqlite", filepath.Join(database, "saved.sqlite"))
	testutil.FailErr(t, "open database", err)
	_, err = db.ExecContext(t.Context(), "CREATE TABLE saved AS SELECT ? AS id", sess.ID)
	testutil.FailErr(t, "close database", db.Close())
	testutil.FailErr(t, "write session row", err)
	return chatScratch{id: sess.ID, scratch: dir, database: database}
}

func (c chatScratch) checkRemoved(t *testing.T) {
	t.Helper()
	for _, dir := range []string{c.scratch, c.database} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be removed: %v", dir, err)
		}
	}
}

func (c chatScratch) checkKept(t *testing.T) {
	t.Helper()
	if info, err := os.Stat(c.scratch); err != nil || !info.IsDir() {
		t.Fatalf("lost scratch for %s: %v", c.id, err)
	}
	saved := url.URL{Scheme: "file", Path: filepath.Join(c.database, "saved.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", saved.String())
	testutil.FailErr(t, "reopen database", err)
	var id string
	err = db.QueryRowContext(t.Context(), "SELECT id FROM saved").Scan(&id)
	testutil.FailErr(t, "close database", db.Close())
	testutil.FailErr(t, "read session row", err)
	if id != c.id {
		t.Fatalf("database holds session %q, want %q", id, c.id)
	}
}

func TestDeletingAChatRemovesScratchForItsWholeTree(t *testing.T) {
	f := newScratchFixture(t)
	root := f.saveChatScratch(t, f.root)
	worker := f.saveChatScratch(t, f.worker)
	other := f.saveChatScratch(t, f.unrelatedChat(t))

	testutil.FailErr(t, "delete chat", f.mgr.Chats.Delete(t.Context(), f.root.ID))
	root.checkRemoved(t)
	worker.checkRemoved(t)
	other.checkKept(t)
}

func TestReclaimScratchProtectsActiveChatAcrossFolderSpellings(t *testing.T) {
	for _, area := range []string{"output", "database", "all"} {
		t.Run(area, func(t *testing.T) {
			f := newScratchFixture(t)
			active := f.saveChatScratch(t, f.root)
			dirs, err := f.folders.DirectoriesFor(t.Context(), f.root.ID)
			testutil.FailErr(t, "locate work areas", err)
			output, err := os.Stat(dirs.Output)
			testutil.FailErr(t, "check original output", err)
			upper := strings.ToUpper(filepath.Base(dirs.Output))
			if upper == filepath.Base(dirs.Output) {
				upper += "-neighbor" // An all-digit name has no case variant.
			}
			other, err := os.Stat(filepath.Join(filepath.Dir(dirs.Output), upper))
			if !os.IsNotExist(err) {
				testutil.FailErr(t, "probe output spelling", err)
				if !os.SameFile(output, other) {
					t.Fatal("unexpected second output folder before setup")
				}
			}
			alias := err == nil
			var neighbors []string
			for kind, path := range map[string]string{"scratch": active.scratch, "output": dirs.Output, "database": active.database} {
				if area != "all" && area != kind {
					continue
				}
				second := filepath.Join(filepath.Dir(path), upper)
				if alias {
					testutil.FailErr(t, "change folder case", os.Rename(path, second))
				} else {
					testutil.FailErr(t, "create separate folder", os.Mkdir(second, 0700))
					neighbors = append(neighbors, second)
				}
			}
			turn := f.mgr.Runner.Execution.Prompt.Acquire(f.root.ID)
			turn.Lock()
			err = f.mgr.Runner.Execution.ReclaimScratch(t.Context())
			turn.Unlock()
			testutil.FailErr(t, "reclaim while active", err)
			active.checkKept(t)
			if _, err := os.Stat(dirs.Output); err != nil {
				t.Fatalf("active output missing: %v", err)
			}
			for _, neighbor := range neighbors {
				if _, err := os.Stat(neighbor); !os.IsNotExist(err) {
					t.Errorf("unclaimed folder %q survived: %v", neighbor, err)
				}
			}
		})
	}
}

func TestReclaimScratchKeepsChatsWithATurnInFlight(t *testing.T) {
	f := newScratchFixture(t)
	root := f.saveChatScratch(t, f.root)
	other := f.saveChatScratch(t, f.unrelatedChat(t))
	legacy, err := f.folders.Ensure(f.worker.ID)
	testutil.FailErr(t, "prepare legacy worker scratch", err)
	testutil.FailErr(t, "write legacy worker scratch", os.WriteFile(filepath.Join(legacy.Scratch, "draft.md"), []byte("x"), 0600))
	testutil.FailErr(t, "migrate worker scratch", f.folders.MigrateLegacy(t.Context()))
	worker := f.toolContext(t, f.worker).Host.SessionScratchDir

	turn := f.mgr.Runner.Execution.Prompt.Acquire(f.worker.ID)
	turn.Lock()
	err = f.mgr.Runner.Execution.ReclaimScratch(t.Context())
	turn.Unlock()
	testutil.FailErr(t, "reclaim scratch", err)
	root.checkKept(t)
	other.checkRemoved(t)
	if _, err := os.Stat(filepath.Join(worker, "draft.md")); err != nil {
		t.Fatalf("scratch of a session mid-turn was removed: %v", err)
	}

	testutil.FailErr(t, "reclaim after turn", f.mgr.Runner.Execution.ReclaimScratch(t.Context()))
	root.checkRemoved(t)
	if _, err := os.Stat(worker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker scratch after the turn: %v", err)
	}
}

func userTurnMessage(role api.MessageRole, visibility api.MessageVisibility) api.Message {
	return api.Message{
		ID:         uuid.NewString(),
		Role:       role,
		Content:    "x",
		Origin:     api.MessageOriginUser,
		Authority:  api.ContentAuthorityUser,
		TrustTier:  api.ContentTrustTierTrusted,
		Visibility: visibility,
		CreatedAt:  time.Now().UTC(),
	}
}

// Writes and client turn lenses share the permanent opener ordinal across host continuations.
func TestToolContextUserTurnTracksSessionCurrentTurn(t *testing.T) {
	ctx := t.Context()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessions, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)

	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	assertTurn := func(step string, want int) {
		t.Helper()
		tctx, err := mgr.ToolContext.Build(ctx, sess, toolprofiles.DefaultToolProfileID, inject.Machine{})
		if err != nil {
			t.Fatalf("%s: buildToolContext: %v", step, err)
		}
		if tctx.Identity.UserTurn != want {
			t.Fatalf("%s: ToolContext.UserTurn = %d, want %d", step, tctx.Identity.UserTurn, want)
		}
		if tctx.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject {
			t.Fatalf("%s: workspace kind = %q, want project", step, tctx.Source.SourceWorkspaceKind)
		}
		resolvedLimits, lookupErr := mgr.Limits.Effective(ctx, sess)
		if lookupErr != nil {
			t.Fatal(lookupErr)
		}
		if tctx.Host.MaxToolSpillBytes != resolvedLimits.MaxToolSpillBytes {
			t.Fatal("tool recovery reads must use the session's spill retention bound")
		}
		hydrated, err := sessions.Sessions.Get(ctx, sess.ID)
		if err != nil {
			t.Fatalf("%s: get session: %v", step, err)
		}
		if hydrated.CurrentTurn != tctx.Identity.UserTurn {
			t.Fatalf("%s: Session.current_turn = %d, ToolContext.UserTurn = %d",
				step, hydrated.CurrentTurn, tctx.Identity.UserTurn)
		}
	}

	assertTurn("before any prompt", 0)

	if err := sessions.Transcript.AppendMessages(ctx, sess.ID,
		userTurnMessage(api.MessageRoleUser, api.MessageVisibilityTranscript)); err != nil {
		t.Fatalf("append first user turn: %v", err)
	}
	assertTurn("first user turn", 1)

	// A host kick and the assistant's own reply are not new turns.
	if err := sessions.Transcript.AppendMessages(ctx, sess.ID,
		userTurnMessage(api.MessageRoleUser, api.MessageVisibilityInternal),
		userTurnMessage(api.MessageRoleAssistant, api.MessageVisibilityTranscript)); err != nil {
		t.Fatalf("append host rows: %v", err)
	}
	assertTurn("after a host kick", 1)

	if err := sessions.Transcript.AppendMessages(ctx, sess.ID,
		userTurnMessage(api.MessageRoleUser, api.MessageVisibilityTranscript)); err != nil {
		t.Fatalf("append second user turn: %v", err)
	}
	assertTurn("second user turn", 2)
}

func TestFilterTouchPathsForProjectDropsMissingPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "internal", "auth"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	got := FilterTouchPathsForProject(dir, []string{"internal/**", "lycaon/**", "lycaon-den/**"})
	if len(got) != 1 || got[0] != "internal/**" {
		t.Fatalf("got %v", got)
	}
}

func TestFilterTouchPathsForProjectKeepsRepoWide(t *testing.T) {
	dir := t.TempDir()
	got := FilterTouchPathsForProject(dir, []string{"**"})
	if len(got) != 1 || got[0] != "**" {
		t.Fatalf("got %v", got)
	}
}

func TestTouchPathAppliesToProjectGlob(t *testing.T) {
	dir := t.TempDir()
	py := filepath.Join(dir, "main.py")
	if err := os.WriteFile(py, []byte("x"), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if !TouchPathAppliesToProject(dir, "**/*.py") {
		t.Fatal("expected **/*.py to match")
	}
	if TouchPathAppliesToProject(dir, "lycaon/**") {
		t.Fatal("expected lycaon/** to miss")
	}
}

type turnClockRecorder struct {
	events []api.TurnClock
}

func (r *turnClockRecorder) ObserveTurnClock(event api.TurnClock) {
	r.events = append(r.events, event)
}

func TestPromptStartsWithFreshTurnClock(t *testing.T) {
	mgr, sessions := newTestManager(t)
	root, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root", err)
	t.Cleanup(func() { progress.ForgetClock(root.ID) })
	observer := &turnClockRecorder{}
	mgr.SetEventPublisher(&events.Publisher{TurnClockObserver: observer})

	for range 2 {
		progress.TurnStarted(root.ID)
		time.Sleep(20 * time.Millisecond)
		progress.TurnFinished(root.ID)
		observer.events = nil
		_, err = mgr.Submissions.Prompt(t.Context(), root.ID, "hello")
		testutil.FailErr(t, "run user prompt", err)
		if len(observer.events) != 3 {
			t.Fatalf("clock edges = %+v, want start, anchor, and finish", observer.events)
		}
		if start := observer.events[0]; !start.Running || start.ActiveMs != 0 || start.OpeningMessageID != "" {
			t.Fatalf("new prompt clock = %+v, want running from zero with no opening yet", start)
		}
		anchor := observer.events[1]
		if !anchor.Running || anchor.OpeningMessageID == "" {
			t.Fatalf("anchored clock = %+v, want running and naming its prompt", anchor)
		}
		opening, err := sessions.Transcript.GetMessage(t.Context(), root.ID, anchor.OpeningMessageID)
		testutil.FailErr(t, "opening message", err)
		if opening.Role != api.MessageRoleUser || opening.Content != "hello" {
			t.Fatalf("opening message = %+v, want the prompt", opening)
		}
		finish := observer.events[2]
		if finish.Running || finish.SettledAt == "" || finish.OpeningMessageID != anchor.OpeningMessageID {
			t.Fatalf("completed prompt clock = %+v, want paused and settled for the same turn", finish)
		}

		durable, ok, err := sessions.Turns.LatestTurnClock(t.Context(), root.ID)
		testutil.FailErr(t, "latest durable clock", err)
		if !ok || durable.OpeningMessageID != anchor.OpeningMessageID || durable.RunningAt != nil || durable.SettledAt == nil {
			t.Fatalf("durable clock = %+v, want the settled turn", durable)
		}
		if durable.ActiveMs != finish.ActiveMs || durable.WorkMs != finish.WorkMs {
			t.Fatalf("durable clock = %+v, published %+v", durable, finish)
		}
	}
}

func TestTurnClockRestoresFromTheStoreAfterRestart(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := t.Context()
	root, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root", err)
	t.Cleanup(func() { progress.ForgetClock(root.ID) })
	_, err = mgr.Submissions.Prompt(ctx, root.ID, "hello")
	testutil.FailErr(t, "run user prompt", err)
	before, err := mgr.Runner.Clocks.Read(ctx, root.ID)
	testutil.FailErr(t, "read running clock", err)

	progress.ForgetClock(root.ID)
	after, err := mgr.Runner.Clocks.Read(ctx, root.ID)
	testutil.FailErr(t, "read restored clock", err)
	if after.OpeningMessageID == "" || after.OpeningMessageID != before.OpeningMessageID {
		t.Fatalf("restored clock = %+v, want turn %q", after, before.OpeningMessageID)
	}
	if after.ActiveMs != before.ActiveMs || after.WorkMs != before.WorkMs || after.Running {
		t.Fatalf("restored clock = %+v, before restart %+v", after, before)
	}
	beforeSettled, err := time.Parse(time.RFC3339Nano, before.SettledAt)
	testutil.FailErr(t, "parse settled_at before restart", err)
	afterSettled, err := time.Parse(time.RFC3339Nano, after.SettledAt)
	testutil.FailErr(t, "parse settled_at after restart", err)
	if !afterSettled.Equal(beforeSettled) {
		t.Fatalf("restored settled_at = %s, want %s", afterSettled, beforeSettled)
	}
}

func TestEvaluateVerdictGroundingHostAssemblesMissingCitations(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, "project-1")
	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create parent", err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at) VALUES ('job-1', ?, ?, 'skeptic', 'challenge the claims', '', ?)`, parent.ProjectID, parent.ID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "record worker dispatch", err)
	child, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{
		AgentType: "skeptic", Prompt: "challenge the claims", WorkerJobID: "job-1",
	})
	testutil.FailErr(t, "create child", err)
	_, err = st.DB().ExecContext(ctx, `UPDATE worker_jobs SET child_session_id = ? WHERE id = 'job-1'`, child.ID)
	testutil.FailErr(t, "bind worker session", err)
	testutil.FailErr(t, "record reviewer evidence", st.Evidence.UpsertEvidenceRecord(ctx, child.ID, evidence.Record{
		Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "auth/session.go",
	}))
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-1", ChildSessionID: child.ID, AgentType: "skeptic", State: "complete",
		Report: workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "Challenged the claims."},
	})
	testutil.FailErr(t, "append worker closeout", st.Transcript.AppendMessages(ctx, parent.ID,
		api.Message{Role: api.MessageRoleUser, Content: "review this"},
		api.Message{Role: api.MessageRoleTool, WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: "job-1", LegID: "leg-skeptic", ChildSessionID: child.ID,
			AgentType: "skeptic", Status: api.WorkerSummaryStatusComplete, Envelope: envelope,
			Grounding: &api.CitationGrounding{Traced: true, Findings: []api.CitationGroundingFinding{{Handle: "read#1"}}},
		}},
	))

	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetWorkerQueue(jobLister{tasks: []api.WorkerTask{{
		AgentType: "skeptic", Status: api.WorkerStatusComplete, Result: &api.WorkerResult{CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}}, ID: "job-1", ParentSessionID: parent.ID, ChildSessionID: child.ID, LegID: "leg-skeptic", CreatedAt: time.Now().UTC(),
	}}}, nil, nil)
	eval, err := mgr.Coordinator.Closeout.EvaluateVerdictGrounding(ctx, parent.ID, nil, nil, []string{"skeptic"})
	testutil.FailErr(t, "evaluate verdict grounding", err)
	if !eval.Code.IsZero() || eval.Grounding == nil {
		t.Fatalf("evaluation = %+v want accepted grounding", eval)
	}
	if !eval.Grounding.HostAssembled || !eval.Grounding.Traced {
		t.Fatalf("grounding = %+v want traced host assembly", eval.Grounding)
	}
	if eval.Grounding.HintCode != policycode.SubmitVerdictCitationsRequired.String() {
		t.Fatalf("hint code = %q", eval.Grounding.HintCode)
	}
	if len(eval.Grounding.CitedEvidence) != 1 || eval.Grounding.CitedEvidence[0].Handle != "leg-skeptic:read#1" {
		t.Fatalf("cited evidence = %+v", eval.Grounding.CitedEvidence)
	}
}

func TestEvaluateVerdictGroundingRejectsInventedCitation(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, "project-1")
	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create parent", err)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())

	eval, err := mgr.Coordinator.Closeout.EvaluateVerdictGrounding(ctx, parent.ID,
		[]api.CitationGroundingCitedEvidence{{Handle: "invented:read#99"}}, nil, nil)
	testutil.FailErr(t, "evaluate invented citation", err)
	if eval.Code.String() != policycode.SubmitVerdictCitationUngrounded.String() || eval.Grounding != nil {
		t.Fatalf("evaluation = %+v want ungrounded rejection", eval)
	}
}

type staticProjectRegistry struct {
	proj *project.Project
}

func (r staticProjectRegistry) Get(_ context.Context, id string) (*project.Project, error) {
	if r.proj != nil && r.proj.ID == id {
		return r.proj, nil
	}
	return nil, os.ErrNotExist
}

func TestWorkerAndParentSameNameScratchPersistReloadAndOpenDistinctBytes(t *testing.T) {
	ctx := t.Context()
	f := newScratchFixture(t)

	parentAreas, err := f.folders.SessionAreasFor(ctx, f.root.ID)
	testutil.FailErr(t, "parent session areas", err)
	workerAreas, err := f.folders.SessionAreasFor(ctx, f.worker.ID)
	testutil.FailErr(t, "worker session areas", err)

	testutil.FailErr(t, "mkdir parent scratch", os.MkdirAll(parentAreas.Scratch, 0700))
	testutil.FailErr(t, "mkdir worker scratch", os.MkdirAll(workerAreas.Scratch, 0700))

	const workerBytes = "worker-secret-bytes\n"
	const parentBytes = "parent-distinct-bytes\n"
	testutil.FailErr(t, "write worker x", os.WriteFile(filepath.Join(workerAreas.Scratch, "x"), []byte(workerBytes), 0600))
	testutil.FailErr(t, "write parent x", os.WriteFile(filepath.Join(parentAreas.Scratch, "x"), []byte(parentBytes), 0600))

	workerOutsideRel, ok := workerAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("worker ToOutsideRel failed for %+v", workerAreas)
	}
	parentOutsideRel, ok := parentAreas.ToOutsideRel("$scratch/x")
	if !ok {
		t.Fatalf("parent ToOutsideRel failed for %+v", parentAreas)
	}

	const outsideRootID = "outside-root"
	f.mgr.Runner.Transcript.SetProjects(staticProjectRegistry{
		proj: &project.Project{
			ID:      testdbseed.DefaultProjectID,
			Outside: project.Root{ID: outsideRootID},
		},
	})

	workerTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    outsideRootID,
		Path:      workerOutsideRel,
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-worker-x",
	}
	parentTarget := api.NavigationTarget{
		ProjectID: testdbseed.DefaultProjectID,
		RootID:    outsideRootID,
		Path:      parentOutsideRel,
		EntryKind: api.NavigationEntryKindFile,
		FileID:    "fid-parent-x",
	}

	workerReply := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Worker wrote $scratch/x and @scratch/x.",
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	testutil.FailErr(t, "persist worker reply", f.mgr.Runner.Transcript.Append(ctx, f.worker.ID, workerReply))

	deliveredSummary := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Delivered summary references $scratch/x and @scratch/x.",
		WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: f.worker.ID, WorkerID: "job-1"},
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	parentReply := api.Message{
		ID:            uuid.NewString(),
		Role:          api.MessageRoleAssistant,
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Parent wrote $scratch/x and @scratch/x.",
		SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentTarget}},
		CreatedAt:     time.Now().UTC(),
	}
	testutil.FailErr(t, "persist parent transcript", f.mgr.Runner.Transcript.Append(ctx, f.root.ID, deliveredSummary, parentReply))

	workerMsgs, err := f.store.Transcript.GetMessages(ctx, f.worker.ID)
	testutil.FailErr(t, "reload worker transcript", err)
	if len(workerMsgs) != 1 || len(workerMsgs[0].NavigationRefs) != 2 {
		t.Fatalf("worker reloaded refs = %+v", workerMsgs)
	}
	for _, ref := range workerMsgs[0].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerOutsideRel {
			t.Fatalf("worker ref = %+v, want %+v", ref, workerTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open worker file", err)
		if string(got) != workerBytes {
			t.Fatalf("worker opened bytes = %q, want %q", got, workerBytes)
		}
	}

	parentMsgs, err := f.store.Transcript.GetMessages(ctx, f.root.ID)
	testutil.FailErr(t, "reload parent transcript", err)
	if len(parentMsgs) != 2 {
		t.Fatalf("parent reloaded msgs = %d, want 2", len(parentMsgs))
	}
	if len(parentMsgs[0].NavigationRefs) != 2 {
		t.Fatalf("delivered worker summary refs = %+v, want 2", parentMsgs[0].NavigationRefs)
	}
	for _, ref := range parentMsgs[0].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != workerTarget.FileID || ref.Path != workerOutsideRel {
			t.Fatalf("delivered summary ref = %+v, want worker %+v", ref, workerTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open delivered worker file", err)
		if string(got) != workerBytes {
			t.Fatalf("delivered worker bytes = %q, want %q", got, workerBytes)
		}
	}
	if len(parentMsgs[1].NavigationRefs) != 2 {
		t.Fatalf("parent reply refs = %+v, want 2", parentMsgs[1].NavigationRefs)
	}
	for _, ref := range parentMsgs[1].NavigationRefs {
		if ref.Status != api.NavigationResolved || ref.FileID != parentTarget.FileID || ref.Path != parentOutsideRel {
			t.Fatalf("parent reply ref = %+v, want parent %+v", ref, parentTarget)
		}
		got, err := os.ReadFile(projectroot.OutsideAbs(ref.Path))
		testutil.FailErr(t, "open parent file", err)
		if string(got) != parentBytes {
			t.Fatalf("parent opened bytes = %q, want %q", got, parentBytes)
		}
	}
}

func TestTouchPathAppliesToProjectGlobPrefixBeforeDoubleStar(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{
		"packages/app/index.ts",
		"docs/guide.md",
	} {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte("ok\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	if !TouchPathAppliesToProject(dir, "packages/*/**") {
		t.Fatal("expected packages/*/** to match packages/app/index.ts")
	}
	if TouchPathAppliesToProject(dir, "packages/*/src/**") {
		t.Fatal("expected packages/*/src/** not to match when no src directory exists")
	}
	if !TouchPathAppliesToProject(dir, "docs/**") {
		t.Fatal("expected literal prefix docs/** to match existing docs directory")
	}
	if TouchPathAppliesToProject(dir, "missing/**") {
		t.Fatal("expected missing/** not to match")
	}

	got := FilterTouchPathsForProject(dir, []string{"packages/*/**", "missing/*/**", "docs/**"})
	want := []string{"packages/*/**", "docs/**"}
	if !slices.Equal(got, want) {
		t.Fatalf("FilterTouchPathsForProject = %v want %v", got, want)
	}
}

func TestTouchPathAppliesToProjectKeepsPatternOnWalkExhaustionAndSkipsGit(t *testing.T) {
	dir := t.TempDir()
	writeFile := func(rel string) {
		t.Helper()
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(abs, []byte("ok\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	for i := range touchPathWalkMaxFiles + 20 {
		writeFile(fmt.Sprintf(".git/objects/f%04d", i))
		writeFile(fmt.Sprintf("aaa/f%04d.txt", i))
		writeFile(fmt.Sprintf("packages/aaa/f%04d.txt", i))
	}
	writeFile("packages/zzz/index.ts")
	writeFile("small/one.txt")

	if !TouchPathAppliesToProject(dir, "packages/*/*.ts") {
		t.Fatal("expected packages/*/*.ts to be kept when walk limit is exhausted before packages/zzz/index.ts")
	}
	if !TouchPathAppliesToProject(dir, "packages/*/**") {
		t.Fatal("expected packages/*/** to match under literal prefix even with 500+ .git and aaa files")
	}
	if TouchPathAppliesToProject(dir, "small/*/*.ts") {
		t.Fatal("expected complete walk without a match to drop small/*/*.ts")
	}
	if TouchPathAppliesToProject(dir, "missing/*/**") {
		t.Fatal("expected missing fixed folder to drop missing/*/** immediately")
	}
}
