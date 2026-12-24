package coordinatorcontrol

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/pkg/api"
	"reflect"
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

func TestAFinishedScanReachesItsWaitsAndWatches(t *testing.T) {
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
	settled := false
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
				OwedResults: func(_ context.Context, sessionID string) ([]loopwake.OwedResult, error) {
					if !settled || sessionID != "sleeping-sess" {
						return nil, nil
					}
					return []loopwake.OwedResult{{Wake: anchor.ScanFinished, Subject: "scan-1", EndsWait: true, StartsTurn: true}}, nil
				},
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
		OnWatchScanFinished: func(_ context.Context, sessionID string, _ api.CodeScan) {
			watched = append(watched, sessionID)
		},
		OwedSessions: func(context.Context, string) ([]string, error) { return []string{"sleeping-sess"}, nil },
		Owed:         &Owed{Runtime: rt},
	}
	for _, status := range append(api.CodeScanStatusActiveValues(), "", "future") {
		scans.Finished(t.Context(), api.CodeScan{ID: "scan-1", Status: status})
		if !loop.Waits.IsSleeping("sleeping-sess") || len(watched) != 0 {
			t.Fatalf("scan status %q consumed a wait or notified %v", status, watched)
		}
	}
	settled = true
	scans.Finished(t.Context(), api.CodeScan{
		ID:            "scan-1",
		Status:        terminal,
		Categories:    []api.ScanCategory{"security"},
		FindingsCount: 2,
	})
	if loop.Waits.IsSleeping("sleeping-sess") {
		t.Fatal("terminal delivery left the subscribed session asleep")
	}
	if want := []string{"sleeping-sess", "watch-sess"}; !reflect.DeepEqual(watched, want) {
		t.Fatalf("watched scan sessions = %v, want %v", watched, want)
	}
}
