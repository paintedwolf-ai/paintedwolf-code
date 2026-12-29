package coordinatorcontrol

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"reflect"
	"strings"
	"testing"
	"time"
)

type scanRecipients struct {
	t       *testing.T
	cursors []string
}

func (s *scanRecipients) WorkspaceNotificationIDs(_ context.Context, path, after string) ([]string, error) {
	if path != "/project" {
		s.t.Fatalf("notification project=%q", path)
	}
	s.cursors = append(s.cursors, after)
	switch after {
	case "":
		return []string{"workflow", "ordinary"}, nil
	case "ordinary":
		return []string{"next"}, nil
	default:
		return nil, nil
	}
}

type scanEvidence struct{}

func (scanEvidence) ActiveRunOwnsScanEvidence(_ context.Context, id string) bool {
	return id == "workflow"
}

func TestScanDeltaPagesRecipientsWithoutDuplicatingWorkflowEvidence(t *testing.T) {
	setupanchor.Install()
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	recipients := &scanRecipients{t: t}
	scans := &Scans{Runtime: rt, Sessions: recipients, Evidence: scanEvidence{}}
	findings := []api.SecurityFinding{{RuleID: "rule", Message: "observed finding"}}
	scans.Delta(t.Context(), api.CodeScan{ID: "scan", CanonicalPath: "/project"}, findings, nil)
	if !reflect.DeepEqual(recipients.cursors, []string{"", "ordinary", "next"}) {
		t.Fatalf("notification pages=%v", recipients.cursors)
	}
	for _, id := range []string{"ordinary", "next"} {
		if _, ok := rt.Anchors().Kicks().PeekPendingKickID(id); !ok {
			t.Fatalf("scan delta omitted recipient %q", id)
		}
	}
	if _, ok := rt.Anchors().Kicks().PeekPendingKickID("workflow"); ok {
		t.Fatal("workflow evidence was duplicated as a global delta")
	}
}

func TestScanDeltaNoticeDistinguishesNewlyRecordedFromIntroducedByEdits(t *testing.T) {
	setupanchor.Install()
	finding := api.SecurityFinding{
		RuleID:  "rule-a",
		Level:   api.FindingLevelHigh,
		Message: "unsafe input",
		Locations: []api.SecurityFindingLocation{{
			URI:       "a.go",
			StartLine: 7,
		}},
	}
	renderNotice := func(t *testing.T, scan api.CodeScan, introduced, fixed []api.SecurityFinding) string {
		t.Helper()
		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		rt.Anchors().Kicks().SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles: []sandbox.ToolProfile{{
				ID:    prompts.CoordinatorProfileID,
				Tools: map[string]bool{"scan_query": true},
			}},
		}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
		testutil.FailErr(t, "build prompt reader", err)
		scans := &Scans{
			Runtime: rt,
			Sessions: &singleScanRecipient{
				sessionID: "sess-1",
			},
		}
		scans.Delta(t.Context(), scan, introduced, fixed)
		if kickID := rt.Anchors().Kicks().TakePendingKickIDUnless("sess-1", nil); kickID == "" {
			t.Fatal("expected scan delta kick to be queued")
		}
		text, lease, ok, err := rt.Anchors().Kicks().RenderPendingNudge(t.Context(), "sess-1", kick.CoordinatorKickRenderContext{Reader: reader})
		testutil.FailErr(t, "render scan delta notice", err)
		if !ok {
			t.Fatal("expected pending scan delta notice")
		}
		rt.Anchors().Kicks().AckPendingNudge("sess-1", lease)
		return text
	}

	t.Run("base already had finding", func(t *testing.T) {
		got := renderNotice(t, api.CodeScan{
			ID:            "scan-preexisting",
			ScannerID:     "sast",
			CanonicalPath: "/project",
			Delta: &api.ScanDelta{
				BaseSnapshotID: "base-1",
				Status:         "complete",
				Counts:         &api.ScanDeltaCounts{Persisted: 1},
			},
		}, []api.SecurityFinding{finding}, nil)
		if !strings.Contains(strings.ToLower(got), "newly recorded") {
			t.Fatalf("notice for pre-existing finding must say newly recorded, got:\n%s", got)
		}
		if strings.Contains(strings.ToLower(got), "introduced by recent edits") {
			t.Fatalf("notice for pre-existing finding must not blame recent edits, got:\n%s", got)
		}
	})

	t.Run("genuinely new finding with completed base comparison", func(t *testing.T) {
		got := renderNotice(t, api.CodeScan{
			ID:            "scan-new",
			ScannerID:     "sast",
			CanonicalPath: "/project",
			Delta: &api.ScanDelta{
				BaseSnapshotID: "base-1",
				Status:         "complete",
				Counts:         &api.ScanDeltaCounts{Introduced: 1},
			},
		}, []api.SecurityFinding{finding}, nil)
		if !strings.Contains(got, "Introduced by recent edits:") {
			t.Fatalf("notice for confirmed introduced finding must say Introduced by recent edits, got:\n%s", got)
		}
	})

	t.Run("no base comparison", func(t *testing.T) {
		got := renderNotice(t, api.CodeScan{
			ID:            "scan-nobase",
			ScannerID:     "sast",
			CanonicalPath: "/project",
		}, []api.SecurityFinding{finding}, []api.SecurityFinding{finding})
		if !strings.Contains(strings.ToLower(got), "newly recorded") {
			t.Fatalf("notice without base must say newly recorded, got:\n%s", got)
		}
		if strings.Contains(strings.ToLower(got), "introduced by recent edits") {
			t.Fatalf("notice without base must not blame recent edits, got:\n%s", got)
		}
		if strings.Contains(strings.ToLower(got), "fixed by recent edits") {
			t.Fatalf("notice without base must not claim fixed by recent edits, got:\n%s", got)
		}
	})

	t.Run("confirmed fixed finding with completed base comparison", func(t *testing.T) {
		got := renderNotice(t, api.CodeScan{
			ID:            "scan-fixed",
			ScannerID:     "sast",
			CanonicalPath: "/project",
			Delta: &api.ScanDelta{
				BaseSnapshotID: "base-1",
				Status:         "complete",
				Counts:         &api.ScanDeltaCounts{Fixed: 1},
			},
		}, nil, []api.SecurityFinding{finding})
		if !strings.Contains(got, "Fixed by recent edits:") {
			t.Fatalf("notice for confirmed fixed finding must say Fixed by recent edits, got:\n%s", got)
		}
	})
}

type singleScanRecipient struct {
	sessionID string
	sent      bool
}

func (s *singleScanRecipient) WorkspaceNotificationIDs(_ context.Context, _, _ string) ([]string, error) {
	if s.sent {
		return nil, nil
	}
	s.sent = true
	return []string{s.sessionID}, nil
}

func TestScanFinishedNotifiesUnwokenWatchSessions(t *testing.T) {
	setupanchor.Install()
	terminal := api.CodeScanStatusTerminalValues()
	if len(terminal) == 0 {
		t.Fatal("no terminal scan delivery can discharge a wait")
	}
	for _, status := range terminal {
		t.Run(string(status), func(t *testing.T) {
			verifyScanWake(t, status)
		})
	}
}

func verifyScanWake(t *testing.T, terminal api.CodeScanStatus) {
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
				QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {},
			}
		},
	})
	loop := rt.CoordinatorLoop()
	loop.Waits.EnterSleep(
		t.Context(),
		"sleeping-sess",
		time.Now().UTC().Add(5*time.Minute),
		"waiting for scan",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerScanDone},
		nil,
		loopwake.SleepMoverHost,
		loopwake.SleepHoldExplicitWait,
	)

	var watched []string
	scans := &Scans{
		Runtime: rt,
		Wait: ScanWaitState{
			Requested: func(_ context.Context, sessionID, scanID string) bool {
				return scanID == "scan-1" && (sessionID == "sleeping-sess" || sessionID == "watch-sess")
			},
		},
		WatchSessions: func(context.Context) ([]string, error) {
			return []string{"sleeping-sess", "unrequested-sess", "watch-sess"}, nil
		},
		OnWatchScanFinished: func(_ context.Context, sessionID string, _ api.CodeScan) bool {
			watched = append(watched, sessionID)
			return true
		},
	}
	for _, status := range append(api.CodeScanStatusActiveValues(), "", "future") {
		scans.Finished(t.Context(), api.CodeScan{ID: "scan-1", Status: status})
		if !loop.Waits.IsSleeping("sleeping-sess") || len(watched) != 0 {
			t.Fatalf("scan status %q consumed a wait or notified %v", status, watched)
		}
	}
	scans.Finished(t.Context(), api.CodeScan{
		ID:            "scan-1",
		Status:        terminal,
		Categories:    []api.ScanCategory{"security"},
		FindingsCount: 2,
	})
	if loop.Waits.IsSleeping("sleeping-sess") {
		t.Fatal("terminal delivery left the subscribed session asleep")
	}
	if !reflect.DeepEqual(watched, []string{"watch-sess"}) {
		t.Fatalf("watched scan sessions = %v, want [watch-sess]", watched)
	}
}
