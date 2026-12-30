package approvals_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestApprovalGrantsMapsBoundedLeasesAndUnavailableRoot(t *testing.T) {
	existing := t.TempDir()
	missing := filepath.Join(t.TempDir(), "gone")
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	grants := approvals.ApprovalGrants([]hitl.ApprovalGrant{
		{
			ID: "grant-root", Scope: hitl.ApprovalGrantScopeDevice,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: existing, Path: &pathgrant.Path{Path: existing, Access: pathgrant.AccessWrite, Tree: true}},
			Title:     "Allow on this device for 30 days", Coverage: existing,
			GrantedAt: now, ExpiresAt: &expires, ExpiresWhen: "in 30 days", ReaskWhen: "confinement changes",
		},
		{
			ID: "grant-missing", Scope: hitl.ApprovalGrantScopeProject,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: missing, Path: &pathgrant.Path{Path: missing, Access: pathgrant.AccessWrite, Tree: true}},
			Title:     "Allow for this project for 7 days", Coverage: missing,
			GrantedAt: now, ExpiresAt: &expires, ExpiresWhen: "in 7 days", ReaskWhen: "project changes",
		},
		{
			ID: "grant-file", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: existing, Path: &pathgrant.Path{Path: existing, Access: pathgrant.AccessRead, Tree: false}},
			Title:     "Allow for this chat", Coverage: existing,
			GrantedAt: now, ExpiresWhen: "when this chat is deleted", ReaskWhen: "chat deleted",
		},
		{
			ID: "grant-once", Scope: hitl.ApprovalGrantScopeOnce,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryDirectIP, Pattern: "once"},
			GrantedAt: now,
		},
	})
	if len(grants) != 3 {
		t.Fatalf("grants = %+v, want 3 (once excluded)", grants)
	}
	byID := map[string]wire.ApprovalGrant{}
	for _, grant := range grants {
		byID[grant.ID] = grant
	}
	if byID["grant-root"].Unavailable {
		t.Fatalf("existing root marked unavailable: %+v", byID["grant-root"])
	}
	wantTreeSummary := "everything in " + filepath.Base(existing) + "/"
	if byID["grant-root"].Subject.Kind != wire.ApprovalSubjectKindPathAccess ||
		byID["grant-root"].Subject.Title != existing ||
		byID["grant-root"].Subject.Summary != wantTreeSummary {
		t.Fatalf("unexpected tree path subject: %+v (want summary %q)", byID["grant-root"].Subject, wantTreeSummary)
	}
	wantFileSummary := filepath.Base(existing) + " only"
	if byID["grant-file"].Subject.Kind != wire.ApprovalSubjectKindPathAccess ||
		byID["grant-file"].Subject.Summary != wantFileSummary {
		t.Fatalf("unexpected file path subject: %+v (want summary %q)", byID["grant-file"].Subject, wantFileSummary)
	}
	if !byID["grant-missing"].Unavailable {
		t.Fatalf("missing root should be unavailable: %+v", byID["grant-missing"])
	}
	if _, hasResolved := byID["grant-root"].Subject.Targets[0].Details["resolved_path"]; hasResolved {
		t.Fatalf("shipped record without ApprovedPath should omit resolved_path: %+v", byID["grant-root"].Subject.Targets[0].Details)
	}
}

func TestApprovalGrantsPreservesGrantedSpellingAndResolvedScope(t *testing.T) {
	canonical := t.TempDir()
	approved := filepath.Join("/tmp", "alias", filepath.Base(canonical))
	now := time.Now().UTC()
	grants := approvals.ApprovalGrants([]hitl.ApprovalGrant{
		{
			ID:           "grant-alias",
			Scope:        hitl.ApprovalGrantScopeDevice,
			Predicate:    hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: canonical, Path: &pathgrant.Path{Path: canonical, Access: pathgrant.AccessWrite, Tree: true}},
			ApprovedPath: approved,
			Title:        "Allow on this device for 30 days",
			GrantedAt:    now,
		},
	})
	if len(grants) != 1 {
		t.Fatalf("grants = %+v, want 1", grants)
	}
	got := grants[0]
	if got.Unavailable {
		t.Fatalf("alias grant with existing canonical root marked unavailable: %+v", got)
	}
	details := got.Subject.Targets[0].Details
	if got.Subject.Title != approved || got.Subject.Targets[0].Label != approved ||
		details["path"] != approved || details["resolved_path"] != canonical {
		t.Fatalf("unexpected aliased path subject: %+v", got.Subject)
	}
}

func TestApprovalGrantsMapsStructuredSubjectsAndSocketUnavailable(t *testing.T) {
	now := time.Now().UTC()
	missingSock := filepath.Join(t.TempDir(), "gone.sock")
	grants := approvals.ApprovalGrants([]hitl.ApprovalGrant{
		{
			ID: "grant-actions", Scope: hitl.ApprovalGrantScopeChat,
			Predicate:      hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryActionSet, Pattern: "digest"},
			ChatSessionID:  "chat-a",
			ExactActionSet: []string{"bash:go test ./...", "bash:go vet ./..."},
			GrantedAt:      now,
		},
		{
			ID: "grant-resources", Scope: hitl.ApprovalGrantScopeDevice,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHostResource, Pattern: "audio.input, screen.capture"},
			GrantedAt: now,
		},
		{
			ID: "grant-sock", Scope: hitl.ApprovalGrantScopeProject,
			Predicate:    hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategorySocketPath, Pattern: missingSock},
			ApprovedPath: missingSock, ResolvedPath: missingSock,
			GrantedAt: now,
		},
	})
	if len(grants) != 3 {
		t.Fatalf("grants = %+v", grants)
	}
	byID := map[string]wire.ApprovalGrant{}
	for _, grant := range grants {
		byID[grant.ID] = grant
	}
	actions := byID["grant-actions"]
	if actions.Subject.Kind != wire.ApprovalSubjectKindActionSet || actions.Subject.Targets[0].Details["action_count"] != 2 {
		t.Fatalf("action count not in subject: %+v", actions.Subject)
	}
	resources := byID["grant-resources"]
	if len(resources.Subject.Targets) != 2 || resources.Subject.Targets[0].Label != "audio.input" || resources.Subject.Targets[1].Label != "screen.capture" {
		t.Fatalf("resource ids not in subject targets: %+v", resources.Subject)
	}
	sock := byID["grant-sock"]
	if !sock.Unavailable {
		t.Fatalf("missing socket should be unavailable: %+v", sock)
	}
	if sock.Repointed {
		t.Fatalf("missing socket must not read as repointed: %+v", sock)
	}
	if sock.Subject.Kind != wire.ApprovalSubjectKindSocketSet || sock.Subject.Title != missingSock || sock.Subject.Targets[0].Details["approved_path"] != missingSock {
		t.Fatalf("socket subject = %+v, want %s", sock.Subject, missingSock)
	}
}

func TestApprovalGrantsProjectsRealEnforcementReach(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		id        string
		scope     hitl.ApprovalGrantScope
		category  hitl.ApprovalGrantCategory
		projectID string
		wantReach wire.ApprovalGrantReach
	}{
		{"host-resource-from-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryHostResource, "project-a", wire.ApprovalGrantReachAllProjects},
		{"path-from-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryPath, "project-a", wire.ApprovalGrantReachAllProjects},
		{"local-port-from-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryLocalPort, "project-a", wire.ApprovalGrantReachAllProjects},
		{"socket-path-from-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategorySocketPath, "project-a", wire.ApprovalGrantReachAllProjects},
		{"secret-redact-from-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategorySecretRedact, "project-a", wire.ApprovalGrantReachAllProjects},
		{"host-bound-to-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryHost, "project-a", wire.ApprovalGrantReachProject},
		{"mcp-bound-to-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryMCP, "project-a", wire.ApprovalGrantReachProject},
		{"package-coord-bound-to-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryPackageCoordinate, "project-a", wire.ApprovalGrantReachProject},
		{"secret-bound-to-a", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategorySecret, "project-a", wire.ApprovalGrantReachProject},
		{"agent-policy-chat-only", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryAgentPolicy, "project-a", wire.ApprovalGrantReachChat},
		{"host-global", hitl.ApprovalGrantScopeDevice, hitl.ApprovalGrantCategoryHost, "", wire.ApprovalGrantReachAllProjects},
		{"project-scope", hitl.ApprovalGrantScopeProject, hitl.ApprovalGrantCategoryHostResource, "project-a", wire.ApprovalGrantReachProject},
		{"chat-scope", hitl.ApprovalGrantScopeChat, hitl.ApprovalGrantCategoryHostResource, "project-a", wire.ApprovalGrantReachChat},
	}
	input := make([]hitl.ApprovalGrant, 0, len(cases))
	for _, tc := range cases {
		input = append(input, hitl.ApprovalGrant{
			ID:        tc.id,
			Scope:     tc.scope,
			ProjectID: tc.projectID,
			Predicate: hitl.ApprovalGrantPredicate{Category: tc.category, Pattern: "example"},
			GrantedAt: now,
		})
	}
	got := approvals.ApprovalGrants(input)
	if len(got) != len(cases) {
		t.Fatalf("got %d grants, want %d", len(got), len(cases))
	}
	byID := make(map[string]wire.ApprovalGrant, len(got))
	for _, row := range got {
		byID[row.ID] = row
	}
	for _, tc := range cases {
		row, ok := byID[tc.id]
		if !ok {
			t.Fatalf("missing grant %s", tc.id)
		}
		if row.Reach != tc.wantReach {
			t.Errorf("%s (%s/%s, project=%q): reach = %q, want %q", tc.id, tc.scope, tc.category, tc.projectID, row.Reach, tc.wantReach)
		}
	}
}

func TestApprovalGrantsRendersExecutionCapabilitySubjectsInPlainWords(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		pattern   string
		wantKind  wire.ApprovalSubjectKind
		wantTitle string
	}{
		{"host_execution", wire.ApprovalSubjectKindHostExecution, hitl.HostExecutionTitle},
		{"process_control", wire.ApprovalSubjectKindProcessControl, hitl.ProcessControlTitle},
		{"credential_store", wire.ApprovalSubjectKindCredentialStore, hitl.CredentialStoreTitle},
		{"process_list", wire.ApprovalSubjectKindAction, hitl.ProcessListTitle},
		{"process_signal", wire.ApprovalSubjectKindActionSet, hitl.ProcessSignalTitle},
	}
	for _, tc := range cases {
		rows := approvals.ApprovalGrants([]hitl.ApprovalGrant{{
			ID: "grant-" + tc.pattern, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "chat-1",
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryExecutionCapability, Pattern: tc.pattern},
			GrantedAt: now,
		}})
		if len(rows) != 1 || rows[0].Subject.Kind != tc.wantKind || rows[0].Subject.Title != tc.wantTitle {
			t.Fatalf("%s: got %+v, want kind=%s title=%q", tc.pattern, rows, tc.wantKind, tc.wantTitle)
		}
	}
}
