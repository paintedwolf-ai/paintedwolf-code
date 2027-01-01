package settings_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOrdinaryOutsideReadOffersFileThenAncestors(t *testing.T) {
	dir := filepath.Join(outsideScratchDir(t), "unattached", t.Name())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	file := filepath.Join(dir, "release.go")

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{file},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	_, offers := filesystemCard(t, action)
	if len(offers) == 0 {
		t.Fatal("expected granted-path offers")
	}
	// Rung 0 is the exact requested file (D2); widening happens via path_rungs at approval time (D9).
	if gp := offers[0].Grant.Predicate.Path; gp == nil || gp.Tree || gp.Path != file || gp.Access != pathgrant.AccessRead {
		t.Fatalf("first rung must be exact requested file %q, got %+v", file, gp)
	}
	for _, offer := range offers {
		gp := offer.Grant.Predicate.Path
		if gp == nil || gp.Access != pathgrant.AccessRead || !pathgrant.Covers(*gp, file, pathgrant.AccessRead) {
			t.Fatalf("%s: offer must cover %q for read, got %+v", offer.Scope, file, gp)
		}
	}
}

func TestDirectoryReadGrantsThatDirectory(t *testing.T) {
	dir := canonDir(t, t.TempDir())
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "grep",
			Files: []string{dir},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	target := gate.FileTarget{Path: dir, Mode: gate.ModeRead}
	decision := &gate.Decision{Primary: api.GateOutsideRootsRead}
	offers, offerErr := settings.GrantedPathOffers(action, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("expected granted-path offers")
	}
	gp := offers[0].Grant.Predicate.Path
	if gp == nil || !gp.Tree || gp.Path != dir {
		t.Fatalf("grep of a directory must grant that directory, got %+v", gp)
	}
}

func TestHomeFileReadOffersHomeAndAncestors(t *testing.T) {
	file := filepath.Join(home(t), "granted-path-exact.txt")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{file},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	target := gate.FileTarget{Path: file, Mode: gate.ModeRead}
	decision := &gate.Decision{Primary: api.GateOutsideRootsRead}
	offers, offerErr := settings.GrantedPathOffers(action, target, decision, nil)
	testutil.FailErr(t, "build approval offers", offerErr)
	if len(offers) == 0 {
		t.Fatal("expected granted-path offers")
	}
	for _, offer := range offers {
		gp := offer.Grant.Predicate.Path
		if gp == nil || !pathgrant.Covers(*gp, file, pathgrant.AccessRead) {
			t.Fatalf("%s: offer must cover the file, got %+v", offer.Scope, gp)
		}
	}
}

func TestTaskReadGrantSilencesLaterReadsInTheFolder(t *testing.T) {
	dir := filepath.Join(outsideScratchDir(t), "unattached", t.Name())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	first := filepath.Join(dir, "release.go")
	sibling := filepath.Join(dir, "client.go")
	outside := filepath.Join(filepath.Dir(dir), "other.go")

	proj := t.TempDir()
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)

	read := func(path, tool string) hitl.ProposedAction {
		return hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool:  tool,
				Files: []string{path},
			},
			Scope: hitl.ActionScope{
				ProjectDir: proj,
				SessionID:  "chat-1",
				ProjectID:  "proj-1",
			},
		}
	}
	firstAction := read(first, "read")
	res, err := g.Evaluate(context.Background(), firstAction)
	testutil.FailErr(t, "evaluate first read", err)
	if !res.Required() || res.Decision == nil || res.Decision.Primary != api.GateOutsideRootsRead {
		t.Fatalf("first outside read must ask outside_roots_read, got %+v", res)
	}
	offers, offerErr := g.GrantOffers(firstAction, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	var task hitl.ApprovalGrant
	for _, offer := range offers {
		if offer.Rung == hitl.ApprovalRungChat {
			task = offer.Grant
			p := pathgrant.Path{Path: dir, Access: pathgrant.AccessRead, Tree: true}
			task.Predicate.Pattern = dir
			task.Predicate.Path = &p
			break
		}
	}
	if task.ID == "" || task.Predicate.Path == nil || !task.Predicate.Path.Tree {
		t.Fatalf("missing folder task grant: %+v", offers)
	}
	_, err = g.ApplyGrant(task)
	testutil.FailErr(t, "ApplyGrant", err)

	for _, tc := range []struct {
		name, tool, path string
	}{
		{"same file", "read", first},
		{"sibling", "read", sibling},
		{"directory grep", "grep", dir},
		{"directory find", "find", dir},
	} {
		got, err := g.Evaluate(context.Background(), read(tc.path, tc.tool))
		testutil.FailErr(t, "evaluate "+tc.name, err)
		if got.Required() {
			t.Fatalf("%s still asked after the folder grant: %+v", tc.name, got)
		}
	}

	outsideRes, err := g.Evaluate(context.Background(), read(outside, "read"))
	testutil.FailErr(t, "evaluate outside", err)
	if !outsideRes.Required() {
		t.Fatal("a path outside the granted folder must still ask")
	}

	writeRes, err := g.Evaluate(context.Background(), hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{sibling},
		},
		Scope: hitl.ActionScope{
			ProjectDir: proj,
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	})
	testutil.FailErr(t, "evaluate write", err)
	if !writeRes.Required() {
		t.Fatal("a read folder grant must not cover writes")
	}
}

// The resolver admits an outside path only through the asked action's file
// access, so a posture that left the read silent would strand it.
func TestOutsideReadAsksWithFileAccessAtEveryPosture(t *testing.T) {
	dir := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), "unattached", t.Name())
	for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
		stageBundledApprovals(t, nil)
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
		testutil.FailErr(t, "NewApprovalStoreAt", err)
		testutil.FailErr(t, "PutGlobal "+string(posture), store.PutGlobal(settings.ApprovalConfig{Posture: posture}))
		g := settings.NewRuleApprovalGate(store, settingstest.EmptySources())

		for _, tool := range []string{"list_dir", "read", "grep", "find"} {
			res, err := g.Evaluate(context.Background(), hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool:  tool,
					Files: []string{dir},
				},
				Scope: hitl.ActionScope{
					ProjectDir: t.TempDir(),
					SessionID:  "chat-1",
					ProjectID:  "proj-1",
				},
			})
			testutil.FailErr(t, string(posture)+" evaluate "+tool, err)
			if !res.Required() || res.Decision == nil || res.Decision.Primary != api.GateOutsideRootsRead {
				t.Fatalf("%s: %s outside the roots must ask outside_roots_read, got %+v", posture, tool, res)
			}
			if len(res.FileAccess) != 1 || res.FileAccess[0].Path != pathgrant.Canonical(dir) || res.FileAccess[0].Access != pathgrant.AccessRead {
				t.Fatalf("%s: %s must carry read access for %s, got %+v", posture, tool, dir, res.FileAccess)
			}
		}
	}
}

// A card says that a file does not exist only when the host looked and found
// none; a path it could not follow gives no such statement.
func TestOnlyAMissingFileIsCalledMissing(t *testing.T) {
	outside := outsideScratchDir(t)
	present, loop := filepath.Join(outside, "present.txt"), filepath.Join(outside, "loop")
	testutil.FailErr(t, "write the present file", os.WriteFile(present, []byte("x"), 0o600))
	testutil.FailErr(t, "link a folder to itself", os.Symlink(loop, loop))
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	g := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	project := t.TempDir()
	for path, missing := range map[string]bool{
		present: false, filepath.Join(outside, "absent.txt"): true, filepath.Join(loop, "notes.txt"): false,
	} {
		res, err := g.Evaluate(t.Context(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "read", Files: []string{path}},
			Scope:      hitl.ActionScope{ProjectDir: project, SessionID: "chat-1", ProjectID: "proj-1"},
		})
		testutil.FailErr(t, "evaluate the read", err)
		if !res.Required() || res.Decision == nil {
			t.Fatalf("reading %s outside the project asks nobody", path)
		}
		said := slices.ContainsFunc(res.Decision.Cited, func(fact gate.Fact) bool { return fact.Key == gate.FactKeyFileExists })
		if said != missing {
			t.Errorf("the card for %s calls it missing: %v, want %v", path, said, missing)
		}
	}
}

func TestTreeGrantDoesNotCoverSensitiveChildren(t *testing.T) {
	dir := filepath.Join(outsideScratchDir(t), "unattached", t.Name())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	ordinary := filepath.Join(dir, "main.go")
	secret := filepath.Join(dir, ".env")

	proj := t.TempDir()
	tmp := t.TempDir()
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{ordinary},
		},
		Scope: hitl.ActionScope{
			ProjectDir: proj,
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	res, err := g.Evaluate(context.Background(), action)
	testutil.FailErr(t, "evaluate ordinary", err)
	offers, offerErr := g.GrantOffers(action, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	var task hitl.ApprovalGrant
	for _, offer := range offers {
		if offer.Rung == hitl.ApprovalRungChat {
			task = offer.Grant
			p := pathgrant.Path{Path: dir, Access: pathgrant.AccessRead, Tree: true}
			task.Predicate.Pattern = dir
			task.Predicate.Path = &p
			break
		}
	}
	if task.ID == "" {
		t.Fatal("missing task grant")
	}
	_, err = g.ApplyGrant(task)
	testutil.FailErr(t, "ApplyGrant", err)

	secretRes, err := g.Evaluate(context.Background(), hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{secret},
		},
		Scope: hitl.ActionScope{
			ProjectDir: proj,
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	})
	testutil.FailErr(t, "evaluate .env", err)
	if !secretRes.Required() {
		t.Fatal("a folder grant must not silence a sensitive file under it")
	}
}

func TestOrdinaryOutsideWriteStartsExactAndCanWiden(t *testing.T) {
	dir := filepath.Join(outsideScratchDir(t), "unattached")
	file := filepath.Join(dir, "out.txt")
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "write",
			Files: []string{file},
		},
		Scope: hitl.ActionScope{
			ProjectDir: t.TempDir(),
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	_, offers := filesystemCard(t, action)
	if len(offers) == 0 {
		t.Fatal("expected granted-path offers")
	}
	// Rung 0 is exact (D2); widening happens via path_rungs at approval time (D9).
	if gp := offers[0].Grant.Predicate.Path; gp == nil || gp.Tree || gp.Path != file || gp.Access != pathgrant.AccessWrite {
		t.Fatalf("first rung must be exact write on %q, got %+v", file, gp)
	}
	for _, offer := range offers {
		gp := offer.Grant.Predicate.Path
		if gp == nil || gp.Access != pathgrant.AccessWrite {
			t.Fatalf("%s: write offer must grant write, got %+v", offer.Scope, gp)
		}
	}
}

func TestDurableTreeGrantSurvivesReloadAndSilencesReads(t *testing.T) {
	dir := filepath.Join(outsideScratchDir(t), "unattached", t.Name())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	first := filepath.Join(dir, "release.go")
	sibling := filepath.Join(dir, "client.go")

	proj := t.TempDir()
	yamlPath := filepath.Join(t.TempDir(), "global.yaml")
	stageBundledApprovals(t, nil)
	store, err := settings.NewApprovalStoreAt(yamlPath)
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	testutil.FailErr(t, "PutGlobal strict", store.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "sensitivepath.Load", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	g := settings.NewRuleApprovalGate(store, sources)

	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{first},
		},
		Scope: hitl.ActionScope{
			ProjectDir: proj,
			SessionID:  "chat-1",
			ProjectID:  "proj-1",
		},
	}
	res, err := g.Evaluate(context.Background(), action)
	testutil.FailErr(t, "evaluate first read", err)
	offers, offerErr := g.GrantOffers(action, res)
	testutil.FailErr(t, "build approval offers", offerErr)
	var project hitl.ApprovalGrant
	for _, offer := range offers {
		// The durable slot is device-scoped for a filesystem crossing.
		if offer.Rung == hitl.ApprovalRungDevice && !offer.Disabled {
			project = offer.Grant
			p := pathgrant.Path{Path: dir, Access: pathgrant.AccessRead, Tree: true}
			project.Predicate.Pattern = dir
			project.Predicate.Path = &p
			break
		}
	}
	if project.ID == "" || project.Predicate.Path == nil || !project.Predicate.Path.Tree {
		t.Fatalf("missing folder durable grant: %+v", offers)
	}
	project.GrantedByPersonID = testutil.HostOwner().ID
	_, err = g.ApplyGrant(project)
	testutil.FailErr(t, "ApplyGrant", err)

	raw, err := os.ReadFile(yamlPath)
	testutil.FailErr(t, "read approvals.yaml", err)
	if !strings.Contains(string(raw), "tree: true") {
		t.Fatalf("durable grant must persist tree: true, got:\n%s", raw)
	}

	store2, err := settings.NewApprovalStoreAt(yamlPath)
	testutil.FailErr(t, "reload store", err)
	g2 := settings.NewRuleApprovalGate(store2, sources)
	got, err := g2.Evaluate(context.Background(), hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool:  "read",
			Files: []string{sibling},
		},
		Scope: hitl.ActionScope{
			ProjectDir: proj,
			SessionID:  "chat-2",
			ProjectID:  "proj-1",
		},
	})
	testutil.FailErr(t, "evaluate sibling after reload", err)
	if got.Required() {
		t.Fatalf("durable tree grant must silence a later read in the folder: %+v", got)
	}
}

// canonDir resolves temp-dir aliases so expectations match minted canonical paths.
func canonDir(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	testutil.FailErr(t, "resolve temp dir", err)
	return resolved
}

// outsideScratchDir creates a unique folder under the user home, outside the
// attached roots and the shared scratch boundary, where an ordinary read
// still crosses into outside-root review.
func outsideScratchDir(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "resolve user home", err)
	base, err := os.MkdirTemp(home, "paintedwolf-fixture-") //nolint:usetesting // Fixture must be outside the temp scratch roots.
	testutil.FailErr(t, "create outside fixture folder", err)
	t.Cleanup(func() { os.RemoveAll(base) })
	resolved, err := filepath.EvalSymlinks(base)
	testutil.FailErr(t, "resolve outside fixture folder", err)
	return resolved
}
