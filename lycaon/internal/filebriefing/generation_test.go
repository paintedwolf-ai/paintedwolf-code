package filebriefing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Summaries are never shown while they are written, so a generation that
// streams publishes only its settled states.
func TestGenerationPublishesNoPartialText(t *testing.T) {
	service, _, _ := serviceFixture(t, generationFunc(func(_ context.Context, _ GenerationRequest, emit func(llm.StreamEvent)) (string, error) {
		emit(llm.StreamEvent{Delta: "- Purpose: Builds"})
		emit(llm.StreamEvent{Delta: " the binary"})
		return recordedSummary, nil
	}))
	hub := events.NewMemoryHub()
	service.events = hub
	target := serviceTarget("main.go")
	stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: target.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()
	_, err = service.Request(t.Context(), target, "manual")
	testutil.FailErr(t, "request", err)
	for _, want := range []string{"pending", "complete"} {
		select {
		case envelope := <-stream:
			var event wire.FileBriefingEvent
			testutil.FailErr(t, "decode", json.Unmarshal(envelope.Data, &event))
			if event.Status != want {
				t.Fatalf("published %q; want %q", event.Status, want)
			}
		case <-t.Context().Done():
			t.Fatalf("no %s event", want)
		}
	}
}

func TestFileBriefingPreviewPersistsFallbackText(t *testing.T) {
	cfg, err := LoadConfig()
	testutil.FailErr(t, "load file briefing config", err)
	briefings, _ := newBriefingStore(t, "project-1", "root-1")
	server := NewService(t.Context(), Dependencies{Store: briefings, Config: cfg})
	briefing := Briefing{
		ProjectID: "project-1", RootID: "root-1", Path: "main.go", TargetKey: "target-1",
		Presentation: "current", SourceSHA256: "sha-1", Trigger: "automatic",
		Status: StatusPending, UpdatedAt: time.Now().UTC(),
	}
	briefing, err = briefings.Start(t.Context(), briefing)
	testutil.FailErr(t, "start file briefing", err)
	server.previewFileBriefing(t.Context(), briefing, "Bounded fallback text.", true)

	got, err := briefings.Get(t.Context(), briefing.ProjectID, briefing.RootID, briefing.Path, briefing.TargetKey)
	testutil.FailErr(t, "get file briefing", err)
	if got.FallbackText != "Bounded fallback text." || !got.Truncated {
		t.Fatalf("preview = %+v", got)
	}
}

func TestFileBriefingLocationsDTOCarriesHostDeclarationIdentity(t *testing.T) {
	locations := fileBriefingLocationsDTO([]Location{{Line: 12, Name: "Serve", Kind: "function"}})
	if len(locations) != 1 || locations[0].Line != 12 || locations[0].Name != "Serve" || locations[0].Kind != "function" {
		t.Fatalf("locations = %+v", locations)
	}
}

func TestFileBriefingJobKeySeparatesGenerationAttempts(t *testing.T) {
	briefing := Briefing{
		ProjectID: "project-1", RootID: "root-1", Path: "main.go", TargetKey: "target-1", AttemptID: "attempt-1",
	}
	first := fileBriefingJobKey(briefing)
	briefing.AttemptID = "attempt-2"
	if second := fileBriefingJobKey(briefing); first == second {
		t.Fatal("generation attempts share a job key")
	}
}

func TestCompletedFileBriefingPartialEndsAtLastUsefulSentence(t *testing.T) {
	value := "Purpose explains the package clearly. Flow was still being"
	if got := completedPartial(value, 20); got != "Purpose explains the package clearly." {
		t.Fatalf("completedPartial = %q", got)
	}
	if got := completedPartial("Too short.", 20); got != "" {
		t.Fatalf("short partial = %q", got)
	}
}

func TestFileBriefingResetsCollectedTextAndClampOnStreamRetry(t *testing.T) {
	t.Run("good_answer_after_reset_drops_abandoned_prefix", func(t *testing.T) {
		service, store, _ := serviceFixture(t, generationFunc(func(_ context.Context, _ GenerationRequest, emit func(llm.StreamEvent)) (string, error) {
			emit(llm.StreamEvent{Delta: "- Purpose: Stale abandoned attempt"})
			emit(llm.StreamEvent{Reset: true})
			emit(llm.StreamEvent{Delta: recordedSummary})
			return "", nil
		}))
		target := serviceTarget("good.go")
		started, err := service.Request(t.Context(), target, "manual")
		testutil.FailErr(t, "request", err)
		service.jobs.scheduler.Wait(t.Context())
		got, err := store.Get(t.Context(), target.ProjectID, target.RootID, target.Input.Path, started.TargetKey)
		testutil.FailErr(t, "get", err)
		if got.Status != StatusComplete || got.Truncated {
			t.Fatalf("got = %+v, want complete and not truncated", got)
		}
		if len(got.Sections) == 0 || strings.Contains(got.Sections[0].Text, "Stale abandoned") {
			t.Fatalf("sections leaked abandoned attempt: %+v", got.Sections)
		}
	})

	t.Run("failed_retry_after_reset_does_not_salvage_abandoned_attempt", func(t *testing.T) {
		service, store, _ := serviceFixture(t, generationFunc(func(_ context.Context, _ GenerationRequest, emit func(llm.StreamEvent)) (string, error) {
			emit(llm.StreamEvent{Delta: strings.Repeat("abandoned partial text ", 20)})
			emit(llm.StreamEvent{Reset: true})
			return "", errors.New("retry stream broke")
		}))
		target := serviceTarget("failed.go")
		started, err := service.Request(t.Context(), target, "manual")
		testutil.FailErr(t, "request", err)
		service.jobs.scheduler.Wait(t.Context())
		got, err := store.Get(t.Context(), target.ProjectID, target.RootID, target.Input.Path, started.TargetKey)
		testutil.FailErr(t, "get", err)
		if got.Status != StatusFailed || got.FallbackText != "" || len(got.Sections) != 0 {
			t.Fatalf("got status=%q fallback=%q sections=%d, want failed with no salvaged fallback or sections", got.Status, got.FallbackText, len(got.Sections))
		}
	})

	t.Run("first_attempt_over_limit_then_short_retry_is_not_marked_truncated", func(t *testing.T) {
		cfg, err := LoadConfig()
		testutil.FailErr(t, "load config", err)
		oversized := strings.Repeat("x", cfg.Generation.MaxOutputChars+50)
		service, store, _ := serviceFixture(t, generationFunc(func(_ context.Context, _ GenerationRequest, emit func(llm.StreamEvent)) (string, error) {
			emit(llm.StreamEvent{Delta: oversized})
			emit(llm.StreamEvent{Reset: true})
			emit(llm.StreamEvent{Delta: recordedSummary})
			return recordedSummary, nil
		}))
		target := serviceTarget("clamp.go")
		started, err := service.Request(t.Context(), target, "manual")
		testutil.FailErr(t, "request", err)
		service.jobs.scheduler.Wait(t.Context())
		got, err := store.Get(t.Context(), target.ProjectID, target.RootID, target.Input.Path, started.TargetKey)
		testutil.FailErr(t, "get", err)
		if got.Status != StatusComplete || got.Truncated {
			t.Fatalf("got status=%q truncated=%v, want complete and not truncated", got.Status, got.Truncated)
		}
	})
}
