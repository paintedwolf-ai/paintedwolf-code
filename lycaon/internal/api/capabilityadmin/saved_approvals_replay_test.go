package capabilityadmin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDevStoreEveningReplaySavedApprovalsList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, grants, expiry := installEveningGrants(t)
		checkEveningGrants(t, h, grants)
		time.Sleep(time.Until(expiry))
		checkEveningGrants(t, h, grants)
	})
}

func installEveningGrants(t *testing.T) (*Handler, []hitl.ApprovalGrant, time.Time) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "create approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	t.Cleanup(gate.Close)
	handler := New(&httpio.Responder{}, withHost(t, Deps{
		Settings: &settings.Service{Approvals: store},
		Gate:     gate,
	}))
	h := &handler

	base := time.Now().UTC().Add(-7 * time.Hour)
	chatID := "33333333-3333-3333-3333-333333333333"
	projectID := "44444444-4444-4444-4444-444444444444"
	projectGranted := base.Add(2*time.Hour + 40*time.Minute)
	projectExpiry := projectGranted.Add(hitl.ProjectLeaseDuration)

	swiftPM := pathgrant.Canonical(filepath.Join(t.TempDir(), "swiftpm"))
	tempItems := pathgrant.Canonical(filepath.Join(t.TempDir(), "TemporaryItems"))
	ptest2 := pathgrant.Canonical(filepath.Join(t.TempDir(), "ptest2"))
	for _, d := range []string{swiftPM, tempItems, ptest2} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(d, 0o755))
	}

	gutenberg := hitl.HostSubjectFromPattern("www.gutenberg.org")
	replay := []hitl.ApprovalGrant{
		{
			ID: "grant_evening_01_port", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "listen and connect on localhost:8765",
			GrantedAt: base, ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryLocalPort, Pattern: "8765 (listen, connect)", LocalPort: &hitl.LocalPort{Port: 8765, Listen: true, Connect: true}},
		},
		{
			ID: "grant_evening_02_open", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "run commands outside the sandbox",
			GrantedAt: base.Add(28 * time.Second), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: "host_execution"},
		},
		{
			ID: "grant_evening_03_page", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/tmp_page_new.html`",
			GrantedAt: base.Add(2*time.Hour + 30*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/tmp_page_new.html", Path: &pathgrant.Path{Path: "/tmp_page_new.html", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_04_pytest", Scope: hitl.ApprovalGrantScopeProject, ProjectID: projectID,
			Title: hitl.TitleAllowForThisProject, Coverage: "run pytest@9.2.0",
			GrantedAt: projectGranted, ExpiresAt: &projectExpiry, ExpiresWhen: hitl.ExpiresIn7DaysOrRevoked, ReaskWhen: "version changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPackageCoordinate, Pattern: "pytest@9.2.0"},
		},
		{
			ID: "grant_evening_05_direct", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "direct network for curl",
			GrantedAt: base.Add(5*time.Hour + 2*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{
				Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: "curl -o Books/1342.txt https://www.gutenberg.org/...",
				DirectIP: &hitl.DirectIPSubject{Lease: hitl.DirectIPLease{
					ActionDigest: "act-curl", RequestDigest: "req-curl", ConfinementDigest: "conf-curl",
					ChatConfinementDigest: "roots:curl", CommandSummary: "curl -o Books/1342.txt https://www.gutenberg.org/...",
				}},
			},
		},
		{
			ID: "grant_evening_06_gutenberg", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "requests to www.gutenberg.org",
			GrantedAt: base.Add(5*time.Hour + 2*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "host changes",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHost, Pattern: "www.gutenberg.org", Host: &gutenberg},
		},
		{
			ID: "grant_evening_07_swiftpm", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + swiftPM + "`",
			GrantedAt: base.Add(5*time.Hour + 4*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: swiftPM, Path: &pathgrant.Path{Path: swiftPM, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_evening_08_tempitems", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + tempItems + "`",
			GrantedAt: base.Add(5*time.Hour + 4*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: tempItems, Path: &pathgrant.Path{Path: tempItems, Access: pathgrant.AccessWrite, Tree: true}},
		},
		{
			ID: "grant_evening_09_bookcheck", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/private/tmp/bookcheck.swift`",
			GrantedAt: base.Add(5*time.Hour + 34*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/private/tmp/bookcheck.swift", Path: &pathgrant.Path{Path: "/private/tmp/bookcheck.swift", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_10_ptest", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes to `/private/tmp/ptest.swift`",
			GrantedAt: base.Add(5*time.Hour + 59*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/private/tmp/ptest.swift", Path: &pathgrant.Path{Path: "/private/tmp/ptest.swift", Access: pathgrant.AccessWrite, Tree: false}},
		},
		{
			ID: "grant_evening_11_ptest2", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chatID,
			Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + ptest2 + "`",
			GrantedAt: base.Add(6*time.Hour + 52*time.Minute), ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "chat deleted",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: ptest2, Path: &pathgrant.Path{Path: ptest2, Access: pathgrant.AccessWrite, Tree: true}},
		},
	}

	for _, g := range replay {
		gCopy := g
		if gCopy.Scope != hitl.ApprovalGrantScopeChat && gCopy.GrantedByPersonID == "" {
			gCopy.GrantedByPersonID = testutil.HostOwner().ID
		}
		_, err := h.Installation.InstallApprovalOption(t.Context(), "cp-"+gCopy.ID, hitl.ApprovalOption{
			Authority: []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityGrant, Grant: &gCopy}},
		})
		testutil.FailErr(t, "install "+gCopy.ID, err)
	}

	// Verify ptest2 tree grant also covers > /tmp/ptest2/main.swift without a second grant.
	grantedRT := grantedpath.NewRuntime()
	grantedRT.SetPathGrantsSource(gate.PathGrants)
	if _, ok := grantedRT.Covers(chatID, projectID, filepath.Join(ptest2, "main.swift"), grantedpath.ModeWrite); !ok {
		t.Fatal("ptest2 folder grant did not cover ptest2/main.swift")
	}

	return h, replay, projectExpiry
}

func checkEveningGrants(t *testing.T, h *Handler, replay []hitl.ApprovalGrant) {
	t.Helper()
	now := time.Now()
	want := make(map[string]bool)
	for _, grant := range replay {
		if grant.ExpiresAt == nil || grant.ExpiresAt.After(now) {
			want[grant.ID] = true
		}
	}
	listed := listGrantsHTTP(t, h, "")
	var lines []string
	for _, g := range listed.Grants {
		if !want[g.ID] {
			t.Errorf("unexpected or duplicate saved approval %q", g.ID)
		}
		delete(want, g.ID)
		if g.ID == "grant_evening_02_open" && g.Subject.Title != hitl.HostExecutionTitle {
			t.Fatalf("execution_capability subject = %q, want %q", g.Subject.Title, hitl.HostExecutionTitle)
		}
		allows := g.Coverage
		if g.Category == wire.ApprovalGrantCategoryPath && g.Subject.Summary != "" {
			allows = fmt.Sprintf("Write · %s", g.Subject.Summary)
		}
		lines = append(lines, fmt.Sprintf("| `%s` | `%s` | `%s` | %s | `%s` | %s |", g.ID, g.Category, g.Subject.Title, allows, g.Scope, g.ExpiresWhen))
	}
	for id := range want {
		t.Errorf("missing saved approval %q", id)
	}
	t.Logf("Saved approvals after dev-store evening replay (%d rows):\n| ID | Kind | Subject | Allows | Scope | Expiry |\n|---|---|---|---|---|---|\n%s",
		len(listed.Grants), strings.Join(lines, "\n"))
}
