package wiring

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/startupprotocol"
)

type fixturePhaseSample struct {
	Count    int
	Duration time.Duration
}

type fixtureHostSample struct {
	mu             sync.Mutex
	phases         map[string]fixturePhaseSample
	options        map[string]int
	projectInserts int
	sessionInserts int
}

var fixtureHostSamples sync.Map

func fixtureHostCost(t *testing.T) *fixtureHostSample {
	t.Helper()
	value, found := fixtureHostSamples.Load(t)
	if found {
		return value.(*fixtureHostSample)
	}
	sample := &fixtureHostSample{
		phases:  make(map[string]fixturePhaseSample),
		options: make(map[string]int),
	}
	fixtureHostSamples.Store(t, sample)
	t.Cleanup(func() {
		fixtureHostSamples.Delete(t)
		sample.mu.Lock()
		defer sample.mu.Unlock()
		record, err := json.Marshal(struct {
			Phases         map[string]fixturePhaseSample
			Options        map[string]int
			ProjectInserts int
			SessionInserts int
		}{sample.phases, sample.options, sample.projectInserts, sample.sessionInserts})
		if err != nil {
			t.Errorf("encode host cost sample: %v", err)
			return
		}
		t.Logf("te03 host cost %s", record)
	})
	return sample
}

func (s *fixtureHostSample) phase(name string) func() {
	start := time.Now()
	return func() {
		duration := time.Since(start)
		s.mu.Lock()
		defer s.mu.Unlock()
		phase := s.phases[name]
		phase.Count++
		phase.Duration += duration
		s.phases[name] = phase
	}
}

func (s *fixtureHostSample) optionGroup(o options) {
	key := fmt.Sprintf("client=%T recording=%t script=%t decider=%T scanners=%t connector=%T matcher=%t packs=%d root=%t manifests=%d topology=%t loop-off=%t pricer=%t model-feed=%t posture=%t web=%T change-debounce=%t file-hold=%t observer=%t",
		o.llmClient, o.recording, o.recordedScript != nil, o.decider, o.useBundledScanners,
		o.mcpConnector, o.secretMatcher != nil, len(o.installedPackDirs), o.configRoot != nil,
		len(o.replaceManifests), o.autoCompleteLegs, o.coordinatorLoopDisabled, o.productionCostPricer,
		o.modelFeedFixture, o.globalApprovalPosture != "", o.webResearchExchange, o.changeDebounce != 0,
		o.fileOperationHold != nil, o.storeCommitObserver != nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.options[key]++
}

func (s *fixtureHostSample) recordWrites(writes []db.TableWrite) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, write := range writes {
		if write.Op != "insert" {
			continue
		}
		switch write.Table {
		case "projects":
			s.projectInserts++
		case "sessions":
			s.sessionInserts++
		}
	}
}

func (s *fixtureHostSample) storePhase() func(startupprotocol.Phase) {
	var finish func()
	return func(phase startupprotocol.Phase) {
		switch phase {
		case startupprotocol.PhaseStore:
			if finish == nil {
				finish = s.phase("AppStore")
			}
		case startupprotocol.PhaseConfiguration, startupprotocol.PhaseRecovery:
			if finish != nil {
				finish()
				finish = nil
			}
		}
	}
}
