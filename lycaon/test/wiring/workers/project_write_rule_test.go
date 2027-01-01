package workers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	landingBase     = "package app\n"
	landingWorkers  = "package app\n\nvar Ready = true\n"
	landingProjects = "package app\n\nvar Started = true\n"
	landingMerged   = "package app\n\nvar Ready, Started = true, true\n"
)

// editedApp is a chat whose worker changed app.go and delivered.
func editedApp(t *testing.T, name string) (f *workerFlow, resultID string) {
	t.Helper()
	f = newWorkerFlow(t, name)
	f.seed("app.go", landingBase)
	f.scripts.Push("implementer", writes("app.go", landingWorkers), delivers("complete", "Edited app.go."))
	f.start("app", "implementer", "Edit app.go.", "app.go")
	f.drain()
	return f, f.result("app", 1).ResultID
}

func landsApp(resultID, resolutions string) api.ToolCall {
	return commandCall(uuid.NewString(), "sqlite3 \"$db/records.db\" <<'SQL'\nINSERT INTO landings(overlay_id, resolutions) VALUES ('"+resultID+"', "+resolutions+");\nSQL")
}

// overlayFile writes a file of the project's settings folder.
func (f *workerFlow) overlayFile(content string, elem ...string) string {
	f.t.Helper()
	path := filepath.Join(append([]string{f.dir, settingsoverlay.DirName()}, elem...)...)
	testutil.FailErr(f.t, "create the folder", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(f.t, "write "+path, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// A landing changes project files without naming one. It obeys a project rule
// on writes, and lands when the rule is gone.
func TestAProjectRuleOnWritesHoldsForALanding(t *testing.T) {
	f, result := editedApp(t, "landing-under-a-rule")
	rule := f.overlayFile("rules:\n  - when: tool_is_write\n    code: PROJECT_DENY_WRITE\n    message: blocked\n", "rules", "rules.yaml")
	if got := f.coordinatorCalls(landsApp(result, "NULL")); !strings.Contains(got, policycode.ApprovalRuleDenied.String()) {
		t.Errorf("under the rule the landing says %s", got)
	}
	f.wantPrimary("app.go", landingBase)
	testutil.FailErr(t, "remove the rule", os.Remove(rule))
	f.coordinatorCalls(landsApp(result, "NULL"))
	f.wantPrimary("app.go", landingWorkers)
}

// answersCards makes one call of the coordinator, allows every card and returns them.
func (f *workerFlow) answersCards(call api.ToolCall) (cards []api.CheckpointEvent) {
	f.t.Helper()
	done := make(chan string, 1)
	go func() { done <- f.coordinatorCalls(call) }()
	testutil.WaitFor(f.t, "the landing settles", func() bool {
		select {
		case result := <-done:
			f.t.Log(result)
			return true
		default:
		}
		pending, err := f.h.Sessions.Checkpoints.ListPending(f.ctx, f.sess.ID, nil)
		if err != nil {
			return false
		}
		for _, card := range pending {
			if slices.ContainsFunc(cards, func(seen api.CheckpointEvent) bool { return seen.ID == card.ID }) {
				continue
			}
			cards = append(cards, card)
			_, err := f.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(f.ctx, f.sess.ID, card.ID, card.ToolApproval.Plan.RecommendedOptionID)
			testutil.FailErr(f.t, "allow the landing", err)
		}
		return false
	})
	return cards
}

// Text that the coordinator writes for a conflict has been seen by nobody, so a
// rule about the file asks, once and with the text. The worker's own text was
// judged when the worker wrote it.
func TestALandingAsksOnceAboutTextThatTheCoordinatorWrote(t *testing.T) {
	merged := strings.ReplaceAll(landingMerged, "\n", `\n`)
	for name, c := range map[string]struct {
		resolutions, want string
		cards             int
	}{
		"written for the conflict": {`json('[{"path":"app.go","content":"` + merged + `"}]')`, landingMerged, 1},
		"the worker's own":         {`json('[{"path":"app.go","action":"keep_theirs"}]')`, landingWorkers, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f, result := editedApp(t, "landing-"+strings.Fields(name)[0])
			f.seed("app.go", landingProjects)
			f.changes(result)
			f.overlayFile("rules:\n  - {category: path, pattern: 'app.go', effect: ask}\n", "approvals.yaml")
			t.Setenv("LYCAON_BYPASS_APPROVALS", "0")

			cards := f.answersCards(landsApp(result, c.resolutions))
			f.wantPrimary("app.go", c.want)
			if len(cards) != c.cards {
				t.Fatalf("the landing asked %d times, want %d", len(cards), c.cards)
			}
			for _, card := range cards {
				changes := card.ToolApproval.Plan.Presentation.FileChanges
				if len(changes) != 1 || changes[0].Path != "app.go" || !strings.Contains(changes[0].After, "var Ready, Started") {
					t.Errorf("the card shows %+v", changes)
				}
			}
		})
	}
}
