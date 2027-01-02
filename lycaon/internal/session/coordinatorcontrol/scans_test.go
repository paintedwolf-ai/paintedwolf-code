package coordinatorcontrol

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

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
	rt.Anchors().SetSessions(testutil.ChatSession)
	recipients := &scanRecipients{t: t}
	scans := &Scans{Runtime: rt, Sessions: recipients, Evidence: scanEvidence{}}
	findings := []api.SecurityFinding{{RuleID: "rule", Message: "observed finding"}}
	scans.Delta(t.Context(), api.CodeScan{ID: "scan", CanonicalPath: "/project"}, ScanDeltaGroups{NewlyRecorded: findings})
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

func TestScanDeltaNoticeSeparatesAttributedAndLedgerOnlyGroups(t *testing.T) {
	setupanchor.Install()
	findingA := api.SecurityFinding{
		RuleID:  "rule-a",
		Level:   api.FindingLevelHigh,
		Message: "edited issue",
		Locations: []api.SecurityFindingLocation{{
			URI:       "a.go",
			StartLine: 7,
		}},
	}
	findingB := api.SecurityFinding{
		RuleID:  "rule-b",
		Level:   api.FindingLevelMedium,
		Message: "preexisting issue",
		Locations: []api.SecurityFindingLocation{{
			URI:       "b.go",
			StartLine: 12,
		}},
	}
	findingC := api.SecurityFinding{
		RuleID:  "rule-c",
		Level:   api.FindingLevelHigh,
		Message: "fixed by edit",
		Locations: []api.SecurityFindingLocation{{
			URI:       "c.go",
			StartLine: 4,
		}},
	}
	findingD := api.SecurityFinding{
		RuleID:  "rule-d",
		Level:   api.FindingLevelLow,
		Message: "cleared from ledger",
		Locations: []api.SecurityFindingLocation{{
			URI:       "d.go",
			StartLine: 9,
		}},
	}
	renderNotice := func(t *testing.T, groups ScanDeltaGroups) string {
		t.Helper()
		rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
		rt.Anchors().SetSessions(testutil.ChatSession)
		rt.Anchors().Kicks().SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles: []sandbox.ToolProfile{{
				ID:    prompts.CoordinatorProfileID,
				Tools: map[string]bool{"command": true},
			}},
			SessionMode: "agent",
		}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
		testutil.FailErr(t, "build prompt reader", err)
		scans := &Scans{
			Runtime: rt,
			Sessions: &singleScanRecipient{
				sessionID: "sess-1",
			},
		}
		scans.Delta(t.Context(), api.CodeScan{
			ID:            "scan-1",
			ScannerID:     "sast",
			CanonicalPath: "/project",
		}, groups)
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

	got := renderNotice(t, ScanDeltaGroups{
		IntroducedByEdits: []api.SecurityFinding{findingA},
		NewlyRecorded:     []api.SecurityFinding{findingB},
		FixedByEdits:      []api.SecurityFinding{findingC},
		Cleared:           []api.SecurityFinding{findingD},
	})
	ordered := []string{
		"Introduced by recent edits (1):",
		"rule-a",
		"Newly recorded (1):",
		"rule-b",
		"Fixed by recent edits (1):",
		"rule-c",
		"No longer reported (1):",
		"rule-d",
	}
	prev := -1
	for _, token := range ordered {
		idx := strings.Index(got, token)
		if idx < 0 {
			t.Fatalf("mixed scan delta notice missing %q:\n%s", token, got)
		}
		if idx <= prev {
			t.Fatalf("mixed scan delta notice out of order for %q (idx=%d <= prev=%d):\n%s", token, idx, prev, got)
		}
		prev = idx
	}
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
	owed := map[string][]loopwake.OwedResult{
		"sleeping-sess": {{Wake: anchor.ScanFinished, Subject: "scan-1", EndsWait: true, StartsTurn: true}},
	}
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: func(_ context.Context, id string) (*api.Session, error) {
					return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
				},
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				},
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
				QueueInform: func(context.Context, string, anchor.ID, anchor.Envelope) {},
				OwedResults: func(_ context.Context, id string) ([]loopwake.OwedResult, error) { return owed[id], nil },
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
			Requested: func(_ context.Context, sessionID, scanID string) (bool, error) {
				return scanID == "scan-1" && (sessionID == "sleeping-sess" || sessionID == "watch-sess"), nil
			},
		},
		WatchSessions: func(context.Context) ([]string, error) {
			return []string{"sleeping-sess", "unrequested-sess", "watch-sess"}, nil
		},
		OwedSessions: func(context.Context, string) ([]string, error) { return []string{"sleeping-sess"}, nil },
		Owed:         &Owed{Runtime: rt},
		OnWatchScanFinished: func(_ context.Context, sessionID string, _ api.CodeScan) error {
			watched = append(watched, sessionID)
			return nil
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
	// The watch store settles a match whose finish its session was already shown.
	if want := []string{"sleeping-sess", "watch-sess"}; !reflect.DeepEqual(watched, want) {
		t.Fatalf("watched scan sessions = %v, want %v", watched, want)
	}
}
