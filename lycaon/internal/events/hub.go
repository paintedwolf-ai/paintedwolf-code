// Package events defines the in-process event hub.
package events

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrReplayUnavailable = errors.New("event replay unavailable")

const (
	// SubscriberBufferSize is the per-subscriber event channel capacity.
	SubscriberBufferSize = 256

	DebounceBoard   = 200 * time.Millisecond
	DebounceSession = 80 * time.Millisecond
	DebounceCost    = 200 * time.Millisecond
	DebounceLLM     = 80 * time.Millisecond
	// DebounceMessagePatch coalesces `message` topic patches for a settled row.
	DebounceMessagePatch = 48 * time.Millisecond
	// DebounceLiveProjection controls the independent live-draft flush.
	DebounceLiveProjection = 48 * time.Millisecond
	// DebounceSourceChanged coalesces equivalent path facets.
	DebounceSourceChanged = 150 * time.Millisecond
	DebounceImmediate     = 0
)

// topicProperties declares each event topic's delivery. Transition topics
// deliver immediately so every state change survives; agent presence does too,
// since a trailing window would drop a short call's start.
type topicProperties struct {
	// debounce is the trailing-edge coalescing window.
	debounce time.Duration
	// attentionLifecycle topics change the attention view when delivered.
	attentionLifecycle bool
}

var topicTable = map[api.EventTopic]topicProperties{
	api.EventTopicSession:            {debounce: DebounceSession, attentionLifecycle: true},
	api.EventTopicMessage:            {debounce: DebounceImmediate},
	api.EventTopicWorker:             {debounce: DebounceImmediate},
	api.EventTopicCheckpoint:         {debounce: DebounceImmediate, attentionLifecycle: true},
	api.EventTopicBoard:              {debounce: DebounceBoard},
	api.EventTopicCost:               {debounce: DebounceCost},
	api.EventTopicLLM:                {debounce: DebounceLLM},
	api.EventTopicContinuationNotice: {debounce: DebounceImmediate},
	api.EventTopicContinuation:       {debounce: DebounceImmediate},
	api.EventTopicActivity:           {debounce: DebounceImmediate},
	api.EventTopicOAR:                {debounce: DebounceImmediate},
	api.EventTopicScan:               {debounce: DebounceImmediate},
	api.EventTopicProviders:          {debounce: DebounceLLM},
	api.EventTopicModelPolicy:        {debounce: DebounceLLM},
	api.EventTopicSettings:           {debounce: DebounceLLM},
	api.EventTopicWorkflow:           {debounce: DebounceImmediate, attentionLifecycle: true},
	api.EventTopicGrounding:          {debounce: DebounceImmediate},
	api.EventTopicFindings:           {debounce: DebounceImmediate},
	api.EventTopicProgress:           {debounce: DebounceImmediate},
	api.EventTopicQueue:              {debounce: DebounceImmediate},
	api.EventTopicProject:            {debounce: DebounceImmediate, attentionLifecycle: true},
	api.EventTopicProjectBackground:  {debounce: DebounceImmediate},
	api.EventTopicProcess:            {debounce: DebounceImmediate},
	api.EventTopicPreview:            {debounce: DebounceImmediate},
	api.EventTopicAttention:          {debounce: DebounceImmediate},
	api.EventTopicCLIOpen:            {debounce: DebounceImmediate},
	api.EventTopicSourceChanged:      {debounce: DebounceSourceChanged},
	api.EventTopicSourceOperation:    {debounce: DebounceImmediate},
	api.EventTopicSourceIndex:        {debounce: DebounceImmediate},
	api.EventTopicFileBriefing:       {debounce: DebounceImmediate},
	api.EventTopicBriefing:           {debounce: DebounceImmediate},
	api.EventTopicArtifact:           {debounce: DebounceImmediate},
	api.EventTopicAgentPresence:      {debounce: DebounceImmediate},
	api.EventTopicEditorDocument:     {debounce: DebounceImmediate},
	api.EventTopicPreflight:          {debounce: DebounceImmediate},
	api.EventTopicTurnClock:          {debounce: DebounceImmediate},
	api.EventTopicTurnLoad:           {debounce: DebounceImmediate},
	api.EventTopicChatVault:          {debounce: DebounceImmediate},
	api.EventTopicSourceView:         {debounce: DebounceImmediate},
	api.EventTopicWatchUpdated:       {debounce: DebounceImmediate},
	api.EventTopicWatchRunUpdated:    {debounce: DebounceImmediate},
}

// DebounceForTopic returns the trailing-edge debounce window for a topic. An
// undeclared topic is delivered immediately, which never drops a change.
func DebounceForTopic(topic api.EventTopic) time.Duration {
	return topicTable[topic].debounce
}

// PublishKey scopes an event's delivery and its debounce coalescing.
type PublishKey struct {
	Project string
	Session string
	// EventID is stable across durable outbox delivery retries.
	EventID string
	// EntityRevision lets projections reject stale updates.
	EntityRevision uint64
	// Facet prevents unrelated updates on one topic from coalescing.
	Facet string
}

func (k PublishKey) Scope() api.EventScope {
	switch {
	case k.Project != "" && k.Session != "":
		return api.EventScope{Kind: api.EventScopeSession, ProjectID: k.Project, SessionID: k.Session}
	case k.Project != "":
		return api.EventScope{Kind: api.EventScopeProject, ProjectID: k.Project}
	default:
		return api.EventScope{Kind: api.EventScopeDevice}
	}
}

// PublishRefusal is the typed reason a hub or outbox refuses an event.
type PublishRefusal string

// PublishRefusalSessionRevisionMissing refuses a session event without an
// entity revision: clients apply session snapshots newest revision first.
const PublishRefusalSessionRevisionMissing PublishRefusal = "session_revision_missing"

func (r PublishRefusal) Error() string { return "event publish refused: " + string(r) }

// ValidatePublishScope rejects a key that lacks the scope its topic requires
// or carries a non-UUID event ID.
// The durable outbox applies it at insert time as well as publish time.
func ValidatePublishScope(topic api.EventTopic, key PublishKey) error {
	if id := strings.TrimSpace(key.EventID); id != "" {
		if err := uuid.Validate(id); err != nil {
			return fmt.Errorf("event topic %q requires a UUID event ID: %w", topic, err)
		}
	}
	if topic == api.EventTopicSession && key.EntityRevision == 0 {
		return PublishRefusalSessionRevisionMissing
	}
	if key.Project != "" {
		if err := uuid.Validate(key.Project); err != nil {
			return fmt.Errorf("event topic %q requires a project UUID: %w", topic, err)
		}
		return nil
	}
	switch topic {
	case api.EventTopicAttention, api.EventTopicCLIOpen, api.EventTopicPreflight,
		api.EventTopicSettings, api.EventTopicProviders, api.EventTopicModelPolicy:
		if key.Session == "" {
			return nil
		}
		return fmt.Errorf("event topic %q requires project scope", topic)
	default:
		return fmt.Errorf("event topic %q requires project scope", topic)
	}
}

// ErrSubscriptionViewer rejects a subscription with no authenticated person.
var ErrSubscriptionViewer = errors.New("event subscription requires a viewer")

// Subscription selects the events one stream delivers.
type Subscription struct {
	// Project narrows project content; empty receives every project.
	Project string
	// Viewer is the person the stream delivers to.
	Viewer people.Person
	// After resumes after a replay cursor; empty starts from now.
	After string
}

// EventHub publishes domain events to SSE subscribers.
type EventHub interface {
	Publish(ctx context.Context, topic api.EventTopic, key PublishKey, data any) error
	// Subscribe registers a stream and queues retained events after sub.After
	// atomically. A cursor outside the retained window is ErrReplayUnavailable.
	Subscribe(ctx context.Context, sub Subscription) (<-chan api.EventEnvelope, func(), error)
	// SubscriberCount reports live subscribers. Presence gates unattended
	// background work on it: zero means no client is watching.
	SubscriberCount() int
}

// ReplayHub exposes the replay boundary a client resumes from.
type ReplayHub interface {
	EventHub
	CurrentCursor() string
}
