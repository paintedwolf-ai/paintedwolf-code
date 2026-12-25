package security

import (
	"errors"
	"runtime"
	"slices"
	"sync"
	"testing"
	"weak"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDetectionPublicationRetainsCompleteGenerations(t *testing.T) {
	t.Parallel()
	var runtime Detections
	if runtime.GateSource() != nil || runtime.MintedCredentialSource() != nil || runtime.EgressSource() != nil {
		t.Fatal("unpublished catalog reported a source")
	}
	matcher := detectionpack.NewMatcher(&detectionpack.Catalog{})
	runtime.Publish(matcher)
	original := runtime.current.Load()
	if original.matcher != matcher || original.gate != runtime.GateSource() || original.gate != runtime.MintedCredentialSource() || original.egress != runtime.EgressSource() {
		t.Fatal("consumers disagree on the published generation")
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 100 {
			runtime.Publish(nil)
			runtime.Publish(matcher)
		}
	})
	for range 3 {
		workers.Go(func() {
			for range 100 {
				current := runtime.current.Load()
				if current != nil && (current.matcher == nil || current.gate == nil || current.egress == nil) {
					t.Error("published an incomplete generation")
				}
			}
		})
	}
	workers.Wait()
	runtime.Publish(nil)
	if runtime.GateSource() != nil || runtime.MintedCredentialSource() != nil || runtime.EgressSource() != nil {
		t.Fatal("withdrawn catalog reported a source")
	}
	if original.matcher != matcher || original.gate == nil || original.egress == nil {
		t.Fatal("publication changed a retained generation")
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

// Packs that cannot be read leave the ones in force, and the next check reads
// them again. With none in force, both consumers learn that nothing was matched.
func TestUnreadDetectionPacksAreReadAgainByTheNextCheck(t *testing.T) {
	t.Parallel()
	var packs Detections
	var outage error
	loaded := detectionpack.NewMatcher(&detectionpack.Catalog{})
	load := func() (*detectionpack.Matcher, error) { return loaded, outage }
	connections := egressDetectionAdapter{source: packs.EgressSource}

	outage = errors.New("packs are unreadable")
	if err := packs.Reload(load); !errors.Is(err, outage) {
		t.Fatalf("failed load reported %v", err)
	}
	citation, matched := connections.Match(confine.EgressDetectionObservation{})
	if packs.GateSource() != nil || !matched || !citation.Unread || !connections.Escalates(citation, gate.PostureLight) {
		t.Fatalf("unread packs passed for an answer: %+v, %t", citation, matched)
	}

	outage = nil
	first := packs.GateSource()
	if first == nil {
		t.Fatal("the next check did not read the packs again")
	}
	if citation, matched := connections.Match(confine.EgressDetectionObservation{}); matched {
		t.Fatalf("empty packs matched %+v", citation)
	}

	outage, loaded = errors.New("packs are unreadable"), detectionpack.NewMatcher(&detectionpack.Catalog{})
	if err := packs.Reload(load); err == nil || packs.GateSource() != first {
		t.Fatalf("a failed reload withdrew the packs in force: %v", err)
	}
	outage = nil
	if next := packs.GateSource(); next == nil || next == first || packs.current.Load().matcher != loaded {
		t.Fatal("the change never came into force")
	}
}
