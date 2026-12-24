package security

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestDetectionPublicationRetainsCompleteGenerations(t *testing.T) {
	t.Parallel()
	var runtime Detections
	withdrawn := func() bool {
		gateSource, err := runtime.GateSource("")
		return gateSource == nil && err != nil && runtime.MintedCredentialSource("") == nil && runtime.EgressSource("") == nil
	}
	if !withdrawn() {
		t.Fatal("unpublished catalog reported a source")
	}
	catalog := &detectionpack.Catalog{Packs: []detectionpack.Pack{{ID: "fixture", Enabled: true}}}
	runtime.Publish(catalog)
	original := runtime.current.Load()
	if withdrawn() || original.catalog != catalog {
		t.Fatal("consumers disagree on the published generation")
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 100 {
			runtime.Publish(nil)
			runtime.Publish(catalog)
		}
	})
	for range 3 {
		workers.Go(func() {
			for range 100 {
				if current := runtime.current.Load(); current != nil {
					if sources, _ := current.forProject("project"); sources.gate == nil || sources.egress == nil {
						t.Error("published an incomplete generation")
					}
				}
			}
		})
	}
	workers.Wait()
	runtime.Publish(nil)
	if !withdrawn() {
		t.Fatal("withdrawn catalog reported a source")
	}
	if retained, _ := original.forProject(""); original.catalog != catalog || retained.gate == nil {
		t.Fatal("publication changed a retained generation")
	}
}

// Every shipped pack that a project turns on runs in that project, through
// whichever consumer reads its rules, and nowhere else.
func TestProjectPacksRunWhereTheProjectTurnsThemOn(t *testing.T) {
	t.Parallel()
	shipped, _ := extpacks.LoadEffectiveDetectionPacks(extpackstest.StockCatalog(t))
	device := t.TempDir()
	var ids []string
	for _, pack := range shipped {
		ids = append(ids, pack.ID)
	}
	testutil.FailErr(t, "turn every pack off on the device", detectionpack.WriteDisabledIDs(device, ids))
	catalog, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: device, Contributed: shipped})
	testutil.FailErr(t, "load packs", err)
	semantics, err := detectionpack.LoadActionSemantics("")
	testutil.FailErr(t, "load action semantics", err)

	dirs := map[string]string{"": "", "other project": t.TempDir()}
	for _, id := range ids {
		dir := t.TempDir()
		overlay := detectionpack.ProjectPacksPath(dir)
		testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(overlay), 0o700))
		testutil.FailErr(t, "write overlay", os.WriteFile(overlay, []byte("packs:\n  - id: "+id+"\n    enabled: true\n"), 0o600))
		dirs[id] = dir
	}
	detections := &Detections{semantics: semantics, projects: func(projectID string) (string, error) { return dirs[projectID], nil }}
	detections.Publish(catalog)
	egress := egressDetectionAdapter{source: detections.EgressSource}

	// matched names the pack whose rule answers for a case in one project.
	matched := func(rule detectionpack.Rule, fixture detectionpack.FixtureCase, projectID string) string {
		if rule.Source == detectionpack.SourceEgressObserved {
			hit, _ := egress.Match(confine.EgressDetectionObservation{ProjectID: projectID,
				Endpoint: egressproxy.Endpoint{Host: fixture.Connection().DestinationHostname, Port: 443, Transport: egressproxy.TransportHTTPConnect}})
			return hit.PackID
		}
		action := fixture.Action()
		action.Scope.ProjectID = projectID
		if detectionpack.EffectFromTags(rule.Tags).MintsCredential {
			hit, _ := detections.MintedCredentialSource(projectID).MintedCredentialRule(action)
			return hit.PackID
		}
		source, err := detections.GateSource(projectID)
		testutil.FailErr(t, "read the packs of "+projectID, err)
		hit, _ := source.MatchAction(action, gate.PostureStrict)
		return hit.PackID
	}
	for _, pack := range shipped {
		data, err := config.Read(config.DetectionPacksDir.Join(pack.ID, detectionpack.PackFixturesFile))
		testutil.FailErr(t, "read fixtures", err)
		corpus, err := detectionpack.ParseFixtures(data)
		testutil.FailErr(t, "parse fixtures", err)
		for _, rule := range pack.Rules {
			row, ok := corpus.RowFor(rule.Slug)
			if !ok || len(row.Positive) == 0 {
				t.Errorf("%s/%s has no case to try", pack.ID, rule.Slug)
				continue
			}
			for project, want := range map[string]string{pack.ID: pack.ID, "other project": "", "": ""} {
				if got := matched(rule, row.Positive[0], project); got != want {
					t.Errorf("%s/%s in project %q answered by pack %q, want %q", pack.ID, rule.Slug, project, got, want)
				}
			}
		}
	}
}

// A project file that cannot be read leaves detection unreported for that
// project alone, and silences none of the device's rules in any consumer.
func TestUnreadableProjectPacksAreUnreportedAndKeepTheDeviceRules(t *testing.T) {
	t.Parallel()
	shipped, _ := extpacks.LoadEffectiveDetectionPacks(extpackstest.StockCatalog(t))
	catalog, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: t.TempDir(), Contributed: shipped})
	testutil.FailErr(t, "load packs", err)
	device := detectionpack.NewMatcher(catalog)

	broken := map[string]string{"not yaml": "packs: [oh no\n", "wrong shape": "packs: aws-cli\n", "a folder": ""}
	dirs := map[string]string{"": "", "sound": t.TempDir()}
	for name, body := range broken {
		dirs[name] = t.TempDir()
		overlay := detectionpack.ProjectPacksPath(dirs[name])
		if body == "" {
			testutil.FailErr(t, "put a folder in its place", os.MkdirAll(overlay, 0o700))
			continue
		}
		testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(overlay), 0o700))
		testutil.FailErr(t, "write overlay", os.WriteFile(overlay, []byte(body), 0o600))
	}
	projects := func(projectID string) (string, error) {
		if dir, ok := dirs[projectID]; ok {
			return dir, nil
		}
		return "", errors.New("the project record is unavailable")
	}
	detections := &Detections{projects: projects}
	detections.Publish(catalog)

	for project, unread := range map[string]bool{"": false, "sound": false, "not yaml": true, "wrong shape": true, "a folder": true, "no record": true} {
		source, err := detections.GateSource(project)
		if (err != nil) != unread {
			t.Errorf("project %q: detection unreported = %v, want %v", project, err, unread)
		}
		if err != nil && dirs[project] != "" && strings.Contains(err.Error(), dirs[project]) {
			t.Errorf("project %q: the reason carries an absolute path: %v", project, err)
		}
		if source == nil || detections.MintedCredentialSource(project) == nil || detections.EgressSource(project) == nil {
			t.Errorf("project %q lost the device's rules", project)
			continue
		}
		for _, pack := range shipped {
			for _, rule := range pack.Rules {
				if rule.Source != detectionpack.SourceEgressObserved {
					continue
				}
				data, err := config.Read(config.DetectionPacksDir.Join(pack.ID, detectionpack.PackFixturesFile))
				testutil.FailErr(t, "read fixtures", err)
				corpus, err := detectionpack.ParseFixtures(data)
				testutil.FailErr(t, "parse fixtures", err)
				row, _ := corpus.RowFor(rule.Slug)
				want, _ := detectionpack.NewEgressSource(device).Match(row.Positive[0].Connection(), "", "")
				got, _ := detections.EgressSource(project).Match(row.Positive[0].Connection(), "", "")
				if got.RuleID != want.RuleID {
					t.Errorf("project %q: %s/%s answered by %q, want %q", project, pack.ID, rule.Slug, got.RuleID, want.RuleID)
				}
			}
		}
	}
}

func installRuntimeFloors(t *testing.T) weak.Pointer[Runtime] {
	t.Helper()
	security := New(t.Context(), nil, nil, nil, nil)
	testutil.FailErr(t, "load permanent credential floors", security.Detections.LoadFloors())
	return weak.Make(security)
}

func TestCredentialFloorDoesNotRetainItsParentRuntime(t *testing.T) {
	retained := installRuntimeFloors(t)
	before := confine.CredentialStorePaths()
	if len(before) == 0 {
		t.Fatal("loaded credential floor is empty")
	}
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil); confine.SetKeyMaterialSource(nil) })
	for range 10 {
		runtime.GC()
		if retained.Value() == nil {
			break
		}
	}
	if retained.Value() != nil {
		t.Fatal("process credential floor retains its parent security runtime")
	}
	if after := confine.CredentialStorePaths(); !slices.Equal(before, after) {
		t.Fatalf("collecting the parent changed the credential floor: before=%v after=%v", before, after)
	}
}
