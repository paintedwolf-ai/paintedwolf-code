package commands

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// unreviewedWitnesses change no file whose change is known before it lands.
var unreviewedWitnesses = map[string]string{
	"mkdir":         "a new folder holds no file",
	"git_commit":    "it records files and changes none",
	"external exec": "the bytes a program writes are not known before it runs; approval rules cover the command",
	"verify":        "the bytes a program writes are not known before it runs; approval rules cover the command",
	"terminal_open": "the bytes a program writes are not known before it runs; approval rules cover the command",
}

// actsBeforeItsChange took effect elsewhere before the change of a file is known.
// Declining the change leaves those records.
var actsBeforeItsChange = map[string]string{
	"http_request": "the request is answered before its file is written",
}

// reviewPlacement puts the review rule and the changed file into a project's
// folders. The changed file is in the folder the chat has open.
type reviewPlacement struct {
	name                        string
	openIsPrimary, ruleIsInOpen bool
	asks                        bool
}

func (p reviewPlacement) folders(t *testing.T, open string) []string {
	t.Helper()
	other := t.TempDir()
	holder := other
	if p.ruleIsInOpen {
		holder = open
	}
	overlay := filepath.Join(holder, settingsoverlay.DirName())
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o700))
	testutil.FailErr(t, "write review rules", os.WriteFile(filepath.Join(overlay, settingsoverlay.BasenameReview), []byte("review_paths:\n  - path: '**'\n"), 0o600))
	if p.openIsPrimary {
		return []string{open, other}
	}
	return []string{other, open}
}

func isReview(card wire.CheckpointEvent) bool {
	return card.Kind == wire.CheckpointKindContentApply ||
		card.ToolApproval != nil && slices.Contains(card.ToolApproval.Plan.Reasons, wire.GateContentReview)
}

// A person who declines a review keeps the file, whichever operation the
// catalog declares would have changed it and whichever folder holds file and
// rule. A folder's own rules leave the primary folder's files alone.
func TestEveryChangeOfAReviewedFileAsks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fetched\n")) }))
	t.Cleanup(server.Close)
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	for _, placement := range []reviewPlacement{
		{name: "primary folder's rule, its file", openIsPrimary: true, ruleIsInOpen: true, asks: true},
		{name: "primary folder's rule, second folder's file", asks: true},
		{name: "second folder's rule, its file", ruleIsInOpen: true, asks: true},
		{name: "second folder's rule, primary folder's file", openIsPrimary: true},
	} {
		t.Run(placement.name, func(t *testing.T) {
			for _, w := range mutatingWitnesses(t, server.URL) {
				if unreviewedWitnesses[w.covers] != "" {
					continue
				}
				t.Run(w.covers, func(t *testing.T) {
					reviews := 0
					before, after, s := runWitness(t, host, w, refusalMode{
						rules: func(refusalWitness) string { return "" }, folders: placement.folders,
						decide: func(t *testing.T, s *commandProgramSession, card wire.CheckpointEvent) {
							if !isReview(card) {
								approveCard(t, s, card)
								return
							}
							reviews++
							declineCard(t, s, card)
						},
					}, template)
					if actsBeforeItsChange[w.covers] != "" {
						after.rows, after.grants = before.rows, before.grants
					}
					changed := before.diff(after)
					if asked := reviews > 0; asked != placement.asks || (len(changed) > 0) == placement.asks {
						t.Errorf("asked = %v, want %v; declined and still changed %v: %s", asked, placement.asks, changed, describeWitness(t, s, w))
					}
				})
			}
		})
	}
}

// A reviewed file that an approval rule also covers raises one card. The rule
// and the review ask about the same change, so one answer settles both.
func TestReviewedChangesUnderAnApprovalRuleAskOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("fetched\n")) }))
	t.Cleanup(server.Close)
	template := newRefusalTemplate(t)
	host := newProgramHost(t)
	placement := reviewPlacement{openIsPrimary: true, ruleIsInOpen: true}
	for _, w := range mutatingWitnesses(t, server.URL) {
		if unreviewedWitnesses[w.covers] != "" {
			continue
		}
		t.Run(w.covers, func(t *testing.T) {
			var cards []wire.CheckpointEvent
			before, after, s := runWitness(t, host, w, refusalMode{
				rules: func(w refusalWitness) string { return w.rule("ask") }, folders: placement.folders,
				decide: func(t *testing.T, s *commandProgramSession, card wire.CheckpointEvent) {
					cards = append(cards, card)
					approveCard(t, s, card)
				},
			}, template)
			asked := slices.DeleteFunc(slices.Clone(cards), func(card wire.CheckpointEvent) bool {
				return !isReview(card) && !slices.Contains(card.ToolApproval.Plan.Reasons, wire.GateUserRule)
			})
			if len(asked) != 1 || !isReview(asked[0]) || len(before.diff(after)) == 0 {
				t.Errorf("%d cards for the review and the rule, want one, and the change landed = %v: %s", len(asked), len(before.diff(after)) > 0, describeWitness(t, s, w))
			}
		})
	}
}
