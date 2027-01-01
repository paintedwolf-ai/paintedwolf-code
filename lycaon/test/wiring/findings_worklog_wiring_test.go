package wiring

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestRecordFindingPublishesFindingsSSE(t *testing.T) {
	const ref = "pkg/foo.go"
	var h *Harness
	scripts := NewQueuedWorkerScripts()
	h = BuildForTest(t, WithLLMClient(scripts.Mock(&h)), WithoutCoordinatorLoop())
	ctx := h.OwnerCtx(t, t.Context())
	dir := h.ProjectDir(t, "findings-sse")
	WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "create fixture directory", os.Mkdir(filepath.Join(dir, "pkg"), 0o700))
	testutil.FailErr(t, "write fixture source", os.WriteFile(filepath.Join(dir, ref), []byte("package foo\n"), 0o600))
	sess1, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "Create session 1", err)
	h.SeedProgress(t, ctx, sess1.ID)

	hub := h.MemoryHub()
	if hub == nil {
		t.Fatal("expected MemoryHub")
	}
	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess1.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "Subscribe", err)
	defer unsub()

	scripts.Push("implementer",
		wire.ToolCall{ID: "observe-finding-source", Name: "command", Args: map[string]any{
			"command": "cat -n " + ref,
		}},
		wire.ToolCall{ID: "record-observed-finding", Name: "command", Args: RowsCommand("INSERT INTO shared_findings(summary, ref) VALUES ('peer-visible finding', '" + ref + "')")},
		wire.ToolCall{ID: "complete-finding-leg", Name: "complete_leg", Args: map[string]any{
			"leg_status":     "partial",
			"brief":          "Recorded the finding.",
			"objectives_met": []any{"Recorded a finding about the observed file."},
			"remaining_risk": []any{"No edit was requested."},
		}},
	)
	call := h.CoordinatorToolContext(t, ctx, sess1, dir)
	call.Identity.ToolCallID = "dispatch-findings-worker"
	_, err = h.ToolRegistry.Run(ctx, "task", TaskToolArgs("implementer", "Read the file and record a finding.", ref), call)
	testutil.FailErr(t, "dispatch findings worker", err)
	testutil.FailErr(t, "drain findings worker", DrainPendingWorkerJobs(ctx, h, sess1.ProjectID, ""))

	store := findings.NewSQLStore(h.DB)
	recorded, _, err := store.Recent(ctx, sess1.ID, "", 0, 2, time.Time{})
	testutil.FailErr(t, "read recorded finding", err)
	if len(recorded) != 1 || recorded[0].Ref != ref {
		t.Fatalf("finding with observed bare-path ref %q was not recorded: %+v", ref, recorded)
	}

	for {
		select {
		case env := <-ch:
			if env.Topic != wire.EventTopicFindings {
				continue
			}
			if env.Scope.Kind != wire.EventScopeSession || env.Scope.ProjectID != sess1.ProjectID || env.Scope.SessionID != sess1.ID {
				t.Fatalf("findings envelope scope = %+v, want session scope project=%q session=%q", env.Scope, sess1.ProjectID, sess1.ID)
			}
			var ev wire.FindingsEvent
			testutil.FailErr(t, "decode findings event", json.Unmarshal(env.Data, &ev))
			if ev.Revision == 0 || env.EntityRevision == 0 || env.EntityRevision != ev.Revision {
				t.Fatalf("envelope entity_revision = %d event revision = %d, want positive and equal", env.EntityRevision, ev.Revision)
			}
			req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess1.ID+"/findings", nil)
			req.Header.Set("Authorization", "Bearer "+h.APIToken)
			w := httptest.NewRecorder()
			h.Server.ServeHTTP(w, req)
			var digest wire.FindingsDigest
			testutil.FailErr(t, "decode digest", json.Unmarshal(w.Body.Bytes(), &digest))
			if digest.Revision != ev.Revision || digest.Revision != env.EntityRevision {
				t.Fatalf("digest revision = %d event revision = %d envelope revision = %d", digest.Revision, ev.Revision, env.EntityRevision)
			}
			if len(digest.Findings) != 1 || digest.Findings[0].Summary != "peer-visible finding" {
				t.Fatalf("findings = %+v", digest.Findings)
			}
			return
		case <-t.Context().Done():
			t.Fatal("timed out waiting for findings SSE")
		}
	}
}
