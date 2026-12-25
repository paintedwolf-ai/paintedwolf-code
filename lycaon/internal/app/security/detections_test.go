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
	"github.com/lycaon/lycaon/internal/securityoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
)

func TestDetectionPublicationRetainsCompleteGenerations(t *testing.T) {
	t.Parallel()
	var runtime Detections
	withdrawn := func() bool {
		return runtime.GateSource() == nil && runtime.MintedCredentialSource() == nil && runtime.EgressSource("") == nil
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
					if sources := current.forProject("project"); sources.gate == nil || sources.egress == nil {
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
	if original.catalog != catalog || original.forProject("").gate == nil {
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
	semantics, err := detectionpack.LoadActionSemantics(securityoverlay.NewDeviceFiles(""))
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
			hit, _ := detections.MintedCredentialSource().MintedCredentialRule(action)
			return hit.PackID
		}
		hit, _ := detections.GateSource().MatchAction(action, gate.PostureStrict)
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

// While a project's choice of packs is unknown, every pack of the device runs
// there and its matches name the fault. Nothing changes elsewhere.
func TestUnknownProjectChoiceRunsEveryDevicePack(t *testing.T) {
	t.Parallel()
	shipped, _ := extpacks.LoadEffectiveDetectionPacks(extpackstest.StockCatalog(t))
	device := t.TempDir()
	var off []string
	for i, pack := range shipped {
		if i%2 == 0 {
			off = append(off, pack.ID)
		}
	}
	testutil.FailErr(t, "turn half of the packs off on the device", detectionpack.WriteDisabledIDs(device, off))
	catalog, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: device, Contributed: shipped})
	testutil.FailErr(t, "load packs", err)

	dirs := map[string]string{"": ""}
	for name, body := range map[string]string{
		"sound": "packs: []\n", "empty": "", "one bad entry": "packs:\n  - {id: no-such-pack, enabled: true}\n",
		"not yaml": "packs: [oh no\n", "wrong shape": "packs: aws-cli\n", "unknown key": "pack:\n  - {id: aws-cli, enabled: true}\n",
		"entry without a pack": "packs:\n  - {enabled: true}\n",
	} {
		dirs[name] = t.TempDir()
		overlay := detectionpack.ProjectPacksPath(dirs[name])
		testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(overlay), 0o700))
		testutil.FailErr(t, "write overlay", os.WriteFile(overlay, []byte(body), 0o600))
	}
	dirs["a folder in its place"] = t.TempDir()
	testutil.FailErr(t, "put a folder in its place", os.MkdirAll(detectionpack.ProjectPacksPath(dirs["a folder in its place"]), 0o700))

	detections := &Detections{projects: func(projectID string) (string, error) {
		if dir, ok := dirs[projectID]; ok {
			return dir, nil
		}
		return "", errors.New("the project record is unavailable")
	}}
	detections.Publish(catalog)
	for project, unknown := range map[string]bool{
		"": false, "sound": false, "empty": false, "one bad entry": false, "not yaml": true, "wrong shape": true,
		"unknown key": true, "entry without a pack": true, "a folder in its place": true, "no record": true,
	} {
		judged := 0
		for _, pack := range shipped {
			offOnDevice := slices.Contains(off, pack.ID)
			for _, rule := range pack.Rules {
				if rule.Source != detectionpack.SourceEgressObserved {
					continue
				}
				data, err := config.Read(config.DetectionPacksDir.Join(pack.ID, detectionpack.PackFixturesFile))
				testutil.FailErr(t, "read fixtures", err)
				corpus, err := detectionpack.ParseFixtures(data)
				testutil.FailErr(t, "parse fixtures", err)
				row, ok := corpus.RowFor(rule.Slug)
				if !ok {
					continue
				}
				judged++
				hit, matched := detections.EgressSource(project).Match(row.Positive[0].Connection(), "", "")
				if (!offOnDevice || unknown) && !matched {
					t.Errorf("project %q: %s/%s did not run", project, pack.ID, rule.Slug)
				}
				if matched && (hit.ProjectFault != "") != (unknown && slices.Contains(off, hit.PackID)) {
					t.Errorf("project %q: a match of %s gives the fault %q", project, hit.PackID, hit.ProjectFault)
				}
				if dirs[project] != "" && strings.Contains(hit.ProjectFault, dirs[project]) {
					t.Errorf("project %q: the fault carries an absolute path: %q", project, hit.ProjectFault)
				}
			}
		}
		if judged == 0 {
			t.Fatal("no shipped rule was judged")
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
