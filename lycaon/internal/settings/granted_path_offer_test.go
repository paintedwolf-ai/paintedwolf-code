package settings_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/floortest"
	"github.com/lycaon/lycaon/pkg/api"
)

func home(t *testing.T) string {
	t.Helper()
	dir, err := os.UserHomeDir()
	testutil.FailErr(t, "os.UserHomeDir failed", err)
	return dir
}

// filesystemCard returns the ladder produced by the bundled location rules.
func filesystemCard(t *testing.T, action hitl.ProposedAction) (*hitl.ApprovalResult, []hitl.ApprovalGrantOffer) {
	t.Helper()
	if action.Scope.ProjectID == "" {
		action.Scope.ProjectID = "project-1"
	}
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "settings.NewApprovalStoreAt failed", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load failed", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)
	res, err := g.Evaluate(context.Background(), action)
	testutil.FailErr(t, "gate.Evaluate failed", err)
	if !res.Required() {
		t.Fatalf("expected a card, got %+v", res)
	}
	offers, offerErr := g.GrantOffers(action, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("filesystem card must offer a ladder")
	}
	return res, offers
}

func TestFilesystemLadderInstallsTheGrantedPath(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	_, offers := filesystemCard(t, action)

	for _, offer := range offers {
		if offer.Grant.ProjectID != "project-1" {
			t.Fatalf("%s: project id = %q", offer.Scope, offer.Grant.ProjectID)
		}
		if len(offer.Authority) != 1 {
			t.Fatalf("%s: authority deltas = %d, want 1", offer.Scope, len(offer.Authority))
		}
		delta := offer.Authority[0]
		if delta.Kind != hitl.AuthorityGrant {
			t.Fatalf("%s: kind = %s, want grant", offer.Scope, delta.Kind)
		}
		if delta.Grant == nil || delta.Grant.Predicate.Path == nil {
			t.Fatalf("%s: a path lease must carry the path predicate", offer.Scope)
		}
		wantHosts := pathgrant.Canonical("/etc/hosts")
		p := delta.Grant.Predicate.Path
		if (!p.Tree && p.Path != wantHosts) || !pathgrant.Covers(*p, wantHosts, pathgrant.AccessWrite) {
			t.Fatalf("%s: path predicate = %+v", offer.Scope, p)
		}
		if p.Access != pathgrant.AccessWrite {
			t.Fatalf("%s: a write tool must grant write", offer.Scope)
		}
		if delta.Grant.ChatSessionID != "chat-1" {
			t.Fatalf("%s: chat session = %q", offer.Scope, delta.Grant.ChatSessionID)
		}
	}
}

func TestFilesystemGrantIdentitySurvivesRootRelocation(t *testing.T) {
	base := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectID:  "project-stable",
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	_, before := filesystemCard(t, base)
	base.Scope.ProjectDir = t.TempDir()
	_, after := filesystemCard(t, base)
	if len(before) != len(after) {
		t.Fatalf("offer counts differ: %d vs %d", len(before), len(after))
	}
	for i := range before {
		if before[i].ID != after[i].ID {
			t.Fatalf("%s grant id changed with root path: %q vs %q", before[i].Scope, before[i].ID, after[i].ID)
		}
	}
}

func TestReadCrossingGrantsOnlyRead(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{filepath.Join(home(t), "Documents", "taxes.pdf")},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	_, offers := filesystemCard(t, action)
	for _, offer := range offers {
		if offer.Grant.Predicate.Path == nil || offer.Grant.Predicate.Path.Access != pathgrant.AccessRead {
			t.Fatalf("%s: a read crossing must grant read only, got %+v", offer.Scope, offer.Grant.Predicate.Path)
		}
	}
}

func TestEveryFilesystemRungIsTimeBounded(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	_, offers := filesystemCard(t, action)
	for _, offer := range offers {
		// Task rungs end with the task; they carry copy, not a resolved timestamp.
		if offer.Rung == hitl.ApprovalRungChat && offer.TTLSeconds == 0 {
			if strings.TrimSpace(offer.ExpiresWhen) == "" {
				t.Fatalf("%s rung does not say when it ends", offer.Scope)
			}
			continue
		}
		// The installer resolves relative TTLs at approval time.
		if offer.Grant.ResolveExpiry(time.Now()) == nil {
			t.Fatalf("%s rung has no expiry", offer.Scope)
		}
		if strings.TrimSpace(offer.ExpiresWhen) == "" {
			t.Fatalf("%s rung does not say when it ends", offer.Scope)
		}
	}
}

// Grant offers name the uncovered path so the resulting lease covers it.
func TestCardNamesTheUncoveredCrossing(t *testing.T) {
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "settings.NewApprovalStoreAt failed", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load failed", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)

	covered := filepath.Join(home(t), ".ssh", "config")
	uncovered := "/etc/hosts"
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{covered, uncovered},
		},
		Scope: hitl.ActionScope{
			ProjectID:     "project-1",
			ProjectDir:    tmp,
			SessionID:     "chat-1",
			RootSessionID: "chat-1",
		},
	}

	// An exact device grant over the first crossing only.
	grant := settings.ApprovalGrant{
		GrantedByPersonID: testutil.HostOwner().ID,
		ID:                "grant-covered",
		Scope:             hitl.ApprovalGrantScopeDevice,
		Category:          settings.ApprovalCategoryPath,
		Pattern:           covered,
		ProjectID:         "project-1",
		Title:             hitl.TitleAllowOnThisDevice,
		Coverage:          hitl.CoverageReadsOf(covered),
		Path:              &pathgrant.Path{Path: covered, Access: pathgrant.AccessRead},
	}
	_, err = store.UpsertGlobalGrant(grant)
	testutil.FailErr(t, "UpsertGlobalGrant failed", err)

	res, err := g.Evaluate(context.Background(), action)
	testutil.FailErr(t, "gate.Evaluate failed", err)
	if !res.Required() {
		t.Fatalf("one uncovered crossing must still ask, got %+v", res)
	}
	var citedPath string
	for _, fact := range res.Decision.Cited {
		if fact.Key == "file.path" {
			citedPath = fact.Value
		}
	}
	if citedPath != uncovered {
		t.Fatalf("card cites %q, want the uncovered crossing %q", citedPath, uncovered)
	}
	// Outside-root read offers cover the parent folder of the uncovered path.
	offers, offerErr := g.GrantOffers(action, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	for _, offer := range offers {
		p := offer.Grant.Predicate.Path
		if p == nil {
			continue
		}
		if !pathgrant.Covers(*p, uncovered, pathgrant.AccessRead) {
			t.Fatalf("offer %s mints a grant over %q, which does not cover %q", offer.ID, p.Path, uncovered)
		}
	}
}

// A project identity makes the day grant project-scoped.
func TestPathDayRungRidesTheProjectCarrier(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectID:  "project-1",
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	_, offers := filesystemCard(t, action)
	for _, offer := range offers {
		if offer.Rung != hitl.ApprovalRungDay {
			continue
		}
		if offer.Scope != hitl.ApprovalGrantScopeProject {
			t.Fatalf("day rung scope = %q, want project when the action has a project identity", offer.Scope)
		}
		return
	}
	t.Fatal("no day rung offered")
}

func TestDayRungCountsFromApproval(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	assertUncappedDayGrant := func(t *testing.T, label string, grant hitl.ApprovalGrant) {
		t.Helper()
		if grant.ExpiresAt != nil {
			t.Fatalf("%s: uncapped day grant set absolute ExpiresAt = %v", label, grant.ExpiresAt)
		}
		if grant.TTLSeconds != hitl.DayRungTTLSeconds {
			t.Fatalf("%s: TTLSeconds = %d, want %d", label, grant.TTLSeconds, hitl.DayRungTTLSeconds)
		}
		t1 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(6 * time.Hour)
		got1 := grant.ResolveExpiry(t1)
		got2 := grant.ResolveExpiry(t2)
		if got1 == nil || !got1.Equal(t1.Add(24*time.Hour)) {
			t.Fatalf("%s: ResolveExpiry(%v) = %v, want %v", label, t1, got1, t1.Add(24*time.Hour))
		}
		if got2 == nil || !got2.Equal(t2.Add(24*time.Hour)) {
			t.Fatalf("%s: ResolveExpiry(%v) = %v, want %v", label, t2, got2, t2.Add(24*time.Hour))
		}
		// Control: an earlier absolute ceiling still bounds the resolved expiry.
		capped := grant
		ceiling := t1.Add(2 * time.Hour)
		capped.ExpiresAt = &ceiling
		if gotCapped := capped.ResolveExpiry(t1); gotCapped == nil || !gotCapped.Equal(ceiling) {
			t.Fatalf("%s: capped ResolveExpiry(%v) = %v, want earlier ceiling %v", label, t1, gotCapped, ceiling)
		}
	}

	res, offers := filesystemCard(t, action)
	foundOffer := false
	for _, offer := range offers {
		if offer.Rung != hitl.ApprovalRungDay {
			continue
		}
		foundOffer = true
		assertUncappedDayGrant(t, "GrantedPathOffers", offer.Grant)
	}
	if !foundOffer {
		t.Fatal("no day rung offered by GrantedPathOffers")
	}

	plan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{{Path: pathgrant.Canonical("/etc/hosts"), Access: pathgrant.AccessWrite, Requested: "/etc/hosts"}},
		action,
		hitl.WithPathDecision(res.Decision),
	)
	testutil.FailErr(t, "hitl.PathAccessPlan", err)
	foundPlanDay := false
	for _, opt := range plan.Options {
		if opt.Rung != hitl.ApprovalRungDay {
			continue
		}
		foundPlanDay = true
		if len(opt.Authority) == 0 || opt.Authority[0].Grant == nil {
			t.Fatalf("PathAccessPlan day option missing grant authority: %+v", opt)
		}
		assertUncappedDayGrant(t, "PathAccessPlan", *opt.Authority[0].Grant)
	}
	if !foundPlanDay {
		t.Fatal("no day rung offered by PathAccessPlan")
	}
}

func TestPathLadderFacesTheTaskRung(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	res, offers := filesystemCard(t, action)
	plan, err := hitl.CompileCheckpointApprovalPlan(hitl.CheckpointRequest{
		ProposedAction: &action, Decision: res.Decision, GrantOffers: offers,
	})
	testutil.FailErr(t, "hitl.CompileCheckpointApprovalPlan failed", err)
	rec, ok := plan.Option(plan.RecommendedOptionID)
	if !ok || rec.Rung != hitl.ApprovalRungChat {
		t.Fatalf("recommended option = %+v, want chat rung", rec)
	}
}

// Secret outbound uses fingerprint release.
func TestSecretOutboundOffersNoPathLadder(t *testing.T) {
	target := gate.FileTarget{Path: "/etc/hosts", Mode: gate.ModeWrite}
	decision := &gate.Decision{Primary: api.GateSecretOutbound}
	offers, offerErr := settings.GrantedPathOffers(hitl.ProposedAction{
		Scope: hitl.ActionScope{
			SessionID: "chat-1",
		},
	}, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if offers != nil {
		t.Fatalf("secret_outbound must offer no path rungs, got %d", len(offers))
	}
}

// A relative path is workspace-relative; the attached roots already answer for it.
func TestRelativeTargetOffersNoLadder(t *testing.T) {
	target := gate.FileTarget{Path: "notes/todo.md", Mode: gate.ModeWrite}
	decision := &gate.Decision{Primary: api.GateSensitiveLocation}
	offers, offerErr := settings.GrantedPathOffers(hitl.ProposedAction{
		Scope: hitl.ActionScope{
			SessionID: "chat-1",
		},
	}, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if offers != nil {
		t.Fatalf("a relative target must offer no rungs, got %d", len(offers))
	}
}

// Each ladder offer keeps one granted_path. Quiet copies the matching grant.
func TestFilesystemLadderCompilesIntoAPlan(t *testing.T) {
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{"/etc/hosts"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
		},
	}
	res, offers := filesystemCard(t, action)
	plan, err := hitl.CompileCheckpointApprovalPlan(hitl.CheckpointRequest{
		ProposedAction: &action, Decision: res.Decision, GrantOffers: offers,
	})
	testutil.FailErr(t, "hitl.CompileCheckpointApprovalPlan failed", err)
	byID := make(map[string]hitl.ApprovalOption, len(plan.Options))
	var taskQuiet hitl.ApprovalOption
	for _, option := range plan.Options {
		byID[option.ID] = option
		if option.Kind == hitl.ApprovalOptionQuiet && option.Rung == hitl.ApprovalRungChat {
			taskQuiet = option
		}
	}
	var dayOpt, chatOpt hitl.ApprovalOption
	for _, option := range plan.Options {
		if option.Kind == hitl.ApprovalOptionLease {
			if n := grantedPathCount(option); n != 1 {
				t.Fatalf("%s granted_path count = %d want 1", option.ID, n)
			}
		}
		switch option.Rung {
		case hitl.ApprovalRungDay:
			dayOpt = option
		case hitl.ApprovalRungChat:
			chatOpt = option
		default:
		}
	}
	if dayOpt.ID == "" || chatOpt.ID == "" {
		t.Fatal("expected day and chat duration options")
	}
	if once := byID["path_access_once"]; grantedPathCount(once) != 0 {
		t.Fatalf("Allow once must not install a granted path: %+v", once.Authority)
	}
	if taskQuiet.ID != "" {
		t.Fatalf("did not expect task quiet option when enabled task lease is present: %+v", taskQuiet)
	}
}

func grantedPathCount(option hitl.ApprovalOption) int {
	n := 0
	for _, delta := range option.Authority {
		if delta.Kind == hitl.AuthorityGrant && delta.Grant != nil && delta.Grant.Predicate.Path != nil {
			n++
		}
	}
	return n
}

func TestALeaseOnOnePathDoesNotCoverAnother(t *testing.T) {
	covered := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), "unattached", t.Name(), "covered")
	uncovered := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), "unattached", t.Name(), "uncovered")
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "settings.NewApprovalStoreAt failed", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load failed", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)

	created, err := g.ApplyGrant(hitl.ApprovalGrant{
		ID:            "grant_tree",
		Scope:         hitl.ApprovalGrantScopeChat,
		Predicate:     hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: covered, Path: &pathgrant.Path{Path: covered, Access: pathgrant.AccessRead, Tree: true}},
		ChatSessionID: "chat-1",
		ProjectID:     "proj-1",
		Title:         hitl.TitleAllowForThisChat,
		Coverage:      hitl.CoverageReadsOfTree(covered),
		GrantedAt:     time.Now().UTC(),
		ExpiresWhen:   hitl.ExpiresWhenChatDeleted,
		ReaskWhen:     hitl.ReaskWhenOutsideFolder,
	})
	testutil.FailErr(t, "ApplyGrant failed", err)
	if !created {
		t.Fatal("the tree lease was not installed")
	}

	action := func(files ...string) hitl.ProposedAction {
		return hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool:  "read",
				Files: files,
			},
			Scope: hitl.ActionScope{
				ProjectDir: t.TempDir(),
				SessionID:  "chat-1",
				ProjectID:  "proj-1",
			},
		}
	}
	res, err := g.Evaluate(context.Background(), action(filepath.Join(covered, "a.go")))
	testutil.FailErr(t, "Evaluate covered failed", err)
	if res.Required() {
		t.Fatal("a path inside the granted tree must not ask again")
	}
	res, err = g.Evaluate(context.Background(),
		action(filepath.Join(covered, "a.go"), filepath.Join(uncovered, "b.go")))
	testutil.FailErr(t, "Evaluate mixed failed", err)
	if !res.Required() {
		t.Fatal("a second path outside the granted tree must still raise a card")
	}
}

func TestDirectoryHierarchyMintsDistinctOptionsAndDefaultsToContainingFolder(t *testing.T) {
	dir := canonDir(t, t.TempDir())
	folder := filepath.Join(dir, "src", "pkg")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	file := filepath.Join(folder, "file.go")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{file}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: t.TempDir(), SessionID: "chat"},
	}
	subj, err := pathgrant.FileToolSubject("read", file, pathgrant.AccessRead, nil)
	testutil.FailErr(t, "FileToolSubject", err)
	plan, err := hitl.PathAccessPlan([]pathgrant.Subject{subj}, action, hitl.WithPathDecision(&gate.Decision{Primary: api.GateOutsideRootsRead}))
	testutil.FailErr(t, "compile path_access plan", err)
	option, ok := plan.Option(plan.RecommendedOptionID)
	if !ok || option.Rung != hitl.ApprovalRungChat || len(plan.PathSubjects) != 1 || plan.PathSubjects[0].Path != file {
		t.Fatalf("wrong default: %+v subjects=%+v", option, plan.PathSubjects)
	}
	plan.PathSubjects[0].Path += string(filepath.Separator) + "."
	if err := plan.Validate(); err == nil {
		t.Fatal("noncanonical path subject was admitted")
	}
}

// A read of a missing path starts at the exact requested path (D2) and offers
// each ancestor rung up to "/" (D3).
func TestMissingTargetStartsExactAndOffersAncestors(t *testing.T) {
	base := canonDir(t, t.TempDir())
	file := filepath.Join(base, "missing", "deep", "file.go")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{file}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: t.TempDir(), SessionID: "chat"},
	}
	target := gate.FileTarget{Path: file, Mode: gate.ModeRead, OutsideRoots: true}
	decision := &gate.Decision{Primary: api.GateOutsideRootsRead}
	offers, offerErr := settings.GrantedPathOffers(action, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("a missing target must still offer rungs")
	}
	if gp := offers[0].Grant.Predicate.Path; gp == nil || gp.Tree || gp.Path != file {
		t.Fatalf("first rung must be exact target %q, got %+v", file, gp)
	}
}

// A missing file inside an existing folder starts at the requested file (D2)
// and offers the containing folder as the next rung (D3).
func TestMissingTargetInExistingFolderOffersFileThenFolder(t *testing.T) {
	folder := filepath.Join(canonDir(t, t.TempDir()), "created")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	file := filepath.Join(folder, "file.go")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{file}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: t.TempDir(), SessionID: "chat"},
	}
	target := gate.FileTarget{Path: file, Mode: gate.ModeRead, OutsideRoots: true}
	decision := &gate.Decision{Primary: api.GateOutsideRootsRead}
	offers, offerErr := settings.GrantedPathOffers(action, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("expected granted-path offers")
	}
	if gp := offers[0].Grant.Predicate.Path; gp == nil || gp.Tree || gp.Path != file {
		t.Fatalf("first rung must be exact file %q, got %+v", file, gp)
	}
}

func TestCredentialStoreReadAsksInsideAnAttachedHome(t *testing.T) {
	floortest.UseBundled(t)
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "approvals.yaml"))
	testutil.FailErr(t, "open approvals", err)
	testutil.FailErr(t, "set balanced", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureBalanced}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load locations", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)
	path := filepath.Join(home(t), ".aws", "credentials")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{path}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: home(t), SessionID: "chat"},
	}
	res, err := g.Evaluate(context.Background(), action)
	testutil.FailErr(t, "review credential read", err)
	if !res.Required() || res.Decision.Primary != api.GateSensitiveLocation {
		t.Fatalf("credential read inside home did not ask: %+v", res)
	}
	wantPath := pathgrant.Canonical(path)
	offers, offerErr := g.GrantOffers(action, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	for _, offer := range offers {
		if offer.Grant.Predicate.Path == nil || offer.Grant.Predicate.Path.Tree || offer.Grant.Predicate.Path.Path != wantPath {
			t.Fatalf("credential read widened: %+v", offer)
		}
	}
}

func TestMultipleReadTargetsOfferOneCrossingHierarchy(t *testing.T) {
	base := outsideScratchDir(t)
	first := filepath.Join(base, "first", "file.go")
	second := filepath.Join(base, "second", "file.go")
	for _, dir := range []string{filepath.Dir(first), filepath.Dir(second)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			testutil.FailErr(t, "create directory", err)
		}
	}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{first, second}},
		Scope:      hitl.ActionScope{ProjectID: "project", ProjectDir: t.TempDir(), SessionID: "chat"},
	}
	_, offers := filesystemCard(t, action)
	if len(offers) == 0 || offers[0].Grant.Predicate.Path == nil || offers[0].Grant.Predicate.Path.Path != first || offers[0].Grant.Predicate.Path.Tree {
		t.Fatalf("first rung must be exact selected target %q: %+v", first, offers)
	}
	if pathgrant.Covers(*offers[0].Grant.Predicate.Path, second, pathgrant.AccessRead) {
		t.Fatal("nearest grant silently covered a sibling crossing")
	}
}
