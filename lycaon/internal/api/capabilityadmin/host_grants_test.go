package capabilityadmin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// settingsEvents records what the handlers publish.
type settingsEvents struct {
	mu        sync.Mutex
	published []wire.SettingsEvent
	facets    []string
}

func (e *settingsEvents) Publish(_ context.Context, topic wire.EventTopic, key events.PublishKey, data any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if event, ok := data.(wire.SettingsEvent); ok && topic == wire.EventTopicSettings {
		e.published = append(e.published, event)
		e.facets = append(e.facets, key.Facet)
	}
	return nil
}

func (*settingsEvents) Subscribe(context.Context, events.Subscription) (<-chan wire.EventEnvelope, func(), error) {
	return nil, func() {}, nil
}

func (*settingsEvents) SubscriberCount() int  { return 0 }
func (*settingsEvents) CurrentCursor() string { return "" }

func (e *settingsEvents) recorded() ([]wire.SettingsEvent, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.published), slices.Clone(e.facets)
}

func createGrantHTTP(t *testing.T, h *Handler, req wire.CreateApprovalGrantRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	testutil.FailErr(t, "encode create request", err)
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/approval-grants", strings.NewReader(string(body)))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.Grants.HandleCreateApprovalGrant(rec, httpReq.WithContext(people.WithCaller(httpReq.Context(), testutil.HostOwner())))
	return rec
}

// A host grant from settings is validated before anything is written: a
// refused request persists no grant and announces no change, and an admitted
// one persists the normalized lease once and announces it on the approvals
// settings area.
func TestSettingsHostGrantPersistsAndAnnouncesOnlyAdmittedLeases(t *testing.T) {
	published := &settingsEvents{}
	s, chat, _ := elevatedTestHandler(t, func(d *Deps) { d.Events = published })
	for name, req := range map[string]wire.CreateApprovalGrantRequest{
		"empty pattern":           {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeDevice},
		"wildcard only":           {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeDevice, HostPattern: "*."},
		"narrower than a site":    {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeDevice, HostPattern: "*.api.example.com"},
		"narrower with a port":    {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeDevice, HostPattern: "*.api.example.com:8443"},
		"project without project": {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeProject, HostPattern: "example.com"},
		"chat scope":              {Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeChat, HostPattern: "example.com"},
		"unknown scope":           {Category: wire.ApprovalGrantCategoryHost, Scope: "forever", HostPattern: "example.com"},
		"uncreatable category":    {Category: wire.ApprovalGrantCategoryHostResource, Scope: wire.ApprovalGrantScopeDevice, HostPattern: "example.com"},
		"unknown category":        {Category: "anything", Scope: wire.ApprovalGrantScopeDevice, HostPattern: "example.com"},
	} {
		rec := createGrantHTTP(t, s, req)
		var failure wire.ErrorResponse
		testutil.FailErr(t, "decode refusal", json.Unmarshal(rec.Body.Bytes(), &failure))
		if rec.Code != http.StatusBadRequest || failure.Code != wire.ApiErrorCodeInvalidRequest {
			t.Errorf("%s answered %d %s, want invalid_request", name, rec.Code, rec.Body.String())
		}
	}
	if grants := s.Grants.Settings.Approvals.GlobalGrants(); len(grants) != 0 {
		t.Fatalf("refused requests persisted grants: %+v", grants)
	}
	if got, _ := published.recorded(); len(got) != 0 {
		t.Fatalf("refused requests announced changes: %+v", got)
	}

	rec := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category: wire.ApprovalGrantCategoryHost, Scope: wire.ApprovalGrantScopeProject, ProjectID: chat.ProjectID, HostPattern: "*.Example.com:8443",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admitted host grant answered %d %s", rec.Code, rec.Body.String())
	}
	var created wire.ApprovalGrant
	testutil.FailErr(t, "decode created grant", json.Unmarshal(rec.Body.Bytes(), &created))
	grants := s.Grants.Settings.Approvals.GlobalGrants()
	if len(grants) != 1 || grants[0].ID != created.ID || created.Category != wire.ApprovalGrantCategoryHost ||
		created.Scope != wire.ApprovalGrantScopeProject || grants[0].ProjectID != chat.ProjectID ||
		grants[0].GrantedByPersonID != testutil.HostOwner().ID || grants[0].Pattern != "*.example.com:8443" {
		t.Fatalf("created %+v persisted %+v, want one normalized project lease with port '*.example.com:8443'", created, grants)
	}
	got, facets := published.recorded()
	want := wire.SettingsEvent{Area: wire.SettingsAreaApprovals, Scope: wire.SettingsScopeGlobal, Action: "updated"}
	if len(got) != 1 || got[0] != want || facets[0] != string(wire.SettingsAreaApprovals) {
		t.Fatalf("announced %+v on %v, want one approvals change", got, facets)
	}
}

// A host-resource grant is elevated exactly when one of its resources
// connects outside the proxy on this platform, with the effect that
// connection carries.
func TestHostResourceGrantsReportTheirConnectionEffects(t *testing.T) {
	resources, err := hostresources.NewService(t.TempDir())
	testutil.FailErr(t, "host resources", err)
	data, err := config.Read(config.HostResources)
	testutil.FailErr(t, "read host resources catalog", err)
	catalog, err := hostresources.ParseCatalog(data, "built-in")
	testutil.FailErr(t, "parse host resources catalog", err)
	var localService, contained string
	for _, def := range catalog.Resources {
		modes := resources.ConnectionModes([]string{def.ID})
		switch {
		case localService == "" && slices.Contains(modes, hostresources.ConnectionLocalService) && !slices.Contains(modes, hostresources.ConnectionDirectIP):
			localService = def.ID
		case contained == "" && len(modes) > 0 && !slices.Contains(modes, hostresources.ConnectionLocalService) && !slices.Contains(modes, hostresources.ConnectionDirectIP):
			contained = def.ID
		}
	}
	if localService == "" || contained == "" {
		t.Fatalf("catalog has no local-service resource (%q) or contained resource (%q) on this platform", localService, contained)
	}
	s, chat, _ := elevatedTestHandler(t, func(d *Deps) { d.HostResources = resources })
	for id, pattern := range map[string]string{
		"grant_local_service": localService,
		"grant_mixed":         contained + "," + localService,
		"grant_contained":     contained,
		"grant_unknown":       "not-a-declared-resource",
	} {
		_, err := s.Access.Gate.ApplyGrant(hitl.ApprovalGrant{ID: id, Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: chat.ID, ProjectID: chat.ProjectID,
			Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryHostResource, Pattern: pattern}})
		testutil.FailErr(t, "install "+id, err)
	}
	summary := elevatedSummary(t, s, chat)
	var ids []string
	for _, row := range summary.Records {
		ids = append(ids, row.ID)
		if !slices.Equal(row.Effects, []wire.ElevatedAccessEffect{wire.ElevatedAccessEffectLocalService}) {
			t.Errorf("%s effects = %v, want the local service effect", row.ID, row.Effects)
		}
	}
	if !slices.Equal(ids, []string{"grant_local_service", "grant_mixed"}) || summary.Total != 2 {
		t.Fatalf("elevated records = %v (total %d), want only the grants naming a local service", ids, summary.Total)
	}
}

func TestDeviceHostGrantWithoutProjectCoversChatsInProjects(t *testing.T) {
	s, chat, _ := elevatedTestHandler(t)
	projectDir := t.TempDir()

	// Create a device-scoped host grant with no project_id, matching RecentAsksStrip.
	rec := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category:    wire.ApprovalGrantCategoryHost,
		Scope:       wire.ApprovalGrantScopeDevice,
		HostPattern: "api.example.com",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create device host grant answered %d %s", rec.Code, rec.Body.String())
	}
	var created wire.ApprovalGrant
	testutil.FailErr(t, "decode created device grant", json.Unmarshal(rec.Body.Bytes(), &created))
	if created.Reach != wire.ApprovalGrantReachAllProjects {
		t.Fatalf("device host grant without project_id reach = %q, want %q", created.Reach, wire.ApprovalGrantReachAllProjects)
	}

	egressAction := func(projectID, host string) hitl.ProposedAction {
		return hitl.ProposedAction{
			Scope: hitl.ActionScope{
				SessionID:  chat.ID,
				ProjectID:  projectID,
				ProjectDir: projectDir,
			},
			Invocation: hitl.ActionInvocation{
				Tool: hitl.NetworkEgressTool,
				Args: map[string]any{"host": host, "port": 443},
			},
			Execution: hitl.ActionExecution{
				Contained: hitl.Contained{
					FSJailed: true,
					Egress:   hitl.ContainedEgressProxy,
					Roots:    []string{projectDir},
				},
			},
		}
	}

	if !s.Access.Gate.GrantCovers(egressAction(chat.ProjectID, "api.example.com")) {
		t.Fatalf("device host grant without project_id did not cover egress in project %q", chat.ProjectID)
	}
	if !s.Access.Gate.GrantCovers(egressAction("other-project", "api.example.com")) {
		t.Fatalf("device host grant without project_id did not cover egress in another project")
	}

	// Control: a device-scoped host grant WITH project_id works in that project and stays bound to it.
	recBound := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category:    wire.ApprovalGrantCategoryHost,
		Scope:       wire.ApprovalGrantScopeDevice,
		ProjectID:   chat.ProjectID,
		HostPattern: "scoped.example.net",
	})
	if recBound.Code != http.StatusCreated {
		t.Fatalf("create project-bound device host grant answered %d %s", recBound.Code, recBound.Body.String())
	}
	var bound wire.ApprovalGrant
	testutil.FailErr(t, "decode bound device grant", json.Unmarshal(recBound.Body.Bytes(), &bound))
	if bound.Reach != wire.ApprovalGrantReachProject {
		t.Fatalf("device host grant with project_id reach = %q, want %q", bound.Reach, wire.ApprovalGrantReachProject)
	}
	if !s.Access.Gate.GrantCovers(egressAction(chat.ProjectID, "scoped.example.net")) {
		t.Fatalf("project-bound device host grant did not cover egress in its own project %q", chat.ProjectID)
	}
	if s.Access.Gate.GrantCovers(egressAction("other-project", "scoped.example.net")) {
		t.Fatalf("project-bound device host grant leaked into other-project")
	}

	// Project-scoped host grant created in Settings works in its own project and stays bound to it.
	recProject := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category:    wire.ApprovalGrantCategoryHost,
		Scope:       wire.ApprovalGrantScopeProject,
		ProjectID:   chat.ProjectID,
		HostPattern: "project-only.example.org",
	})
	if recProject.Code != http.StatusCreated {
		t.Fatalf("create project host grant answered %d %s", recProject.Code, recProject.Body.String())
	}
	var projectGrant wire.ApprovalGrant
	testutil.FailErr(t, "decode project grant", json.Unmarshal(recProject.Body.Bytes(), &projectGrant))
	if projectGrant.Reach != wire.ApprovalGrantReachProject {
		t.Fatalf("project host grant reach = %q, want %q", projectGrant.Reach, wire.ApprovalGrantReachProject)
	}
	if !s.Access.Gate.GrantCovers(egressAction(chat.ProjectID, "project-only.example.org")) {
		t.Fatalf("project host grant did not cover egress in its own project %q", chat.ProjectID)
	}
	if s.Access.Gate.GrantCovers(egressAction("other-project", "project-only.example.org")) {
		t.Fatalf("project host grant leaked into other-project")
	}

	// P3452: a site permission covers only network egress, not other tools with a host argument.
	otherToolAction := egressAction(chat.ProjectID, "project-only.example.org")
	otherToolAction.Invocation.Tool = "mcp__remote__connect"
	if s.Access.Gate.GrantCovers(otherToolAction) {
		t.Fatalf("host grant matched non-network tool %q with host argument", otherToolAction.Invocation.Tool)
	}
}

func TestCreateApprovalGrantRepeatedReturnsInForceExpiry(t *testing.T) {
	s, chat, _ := elevatedTestHandler(t)
	firstExpiry := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	secondExpiry := firstExpiry.Add(24 * time.Hour)

	rec1 := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category:    wire.ApprovalGrantCategoryHost,
		Scope:       wire.ApprovalGrantScopeProject,
		ProjectID:   chat.ProjectID,
		HostPattern: "repeat.example.test",
		ExpiresAt:   &firstExpiry,
	})
	if rec1.Code != http.StatusCreated {
		t.Fatalf("first create answered %d %s", rec1.Code, rec1.Body.String())
	}
	var first wire.ApprovalGrant
	testutil.FailErr(t, "decode first grant", json.Unmarshal(rec1.Body.Bytes(), &first))

	rec2 := createGrantHTTP(t, s, wire.CreateApprovalGrantRequest{
		Category:    wire.ApprovalGrantCategoryHost,
		Scope:       wire.ApprovalGrantScopeProject,
		ProjectID:   chat.ProjectID,
		HostPattern: "repeat.example.test",
		ExpiresAt:   &secondExpiry,
	})
	if rec2.Code != http.StatusCreated {
		t.Fatalf("second create answered %d %s", rec2.Code, rec2.Body.String())
	}
	var second wire.ApprovalGrant
	testutil.FailErr(t, "decode second grant", json.Unmarshal(rec2.Body.Bytes(), &second))
	if second.ID != first.ID {
		t.Fatalf("repeated create returned id %q, want %q", second.ID, first.ID)
	}
	if second.ExpiresAt == nil || !second.ExpiresAt.Equal(firstExpiry) {
		t.Fatalf("repeated create answered expires_at=%v, want in-force %v", second.ExpiresAt, firstExpiry)
	}
}
