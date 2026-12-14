// Package hostpower keeps the host available while authoritative work is active.
package hostpower

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

const retryDelay = 5 * time.Second

// Lease is a held operating-system sleep assertion.
type Lease interface {
	Release() error
	Done() <-chan error
	// Provider names the operating-system protocol holding the assertion.
	Provider() string
}

// Inhibitor discovers and acquires sleep assertions from the platform.
type Inhibitor interface {
	// Availability is nil when an assertion can be requested, otherwise the reason it cannot.
	Availability(context.Context) error
	Acquire(context.Context) (Lease, error)
}

// ProviderReasonCode classifies why an inhibition protocol cannot be used.
type ProviderReasonCode string

const (
	// ReasonBusUnreachable is a bus the protocol lives on that cannot be reached.
	ReasonBusUnreachable ProviderReasonCode = "bus_unreachable"
	// ReasonNotServed is a protocol with neither an owner nor an activation contract.
	ReasonNotServed ProviderReasonCode = "not_served"
	// ReasonPermissionDenied is an explicit native authorization refusal.
	ReasonPermissionDenied ProviderReasonCode = "permission_denied"
	// ReasonUnsupportedOperation is a native interface that lacks the operation.
	ReasonUnsupportedOperation ProviderReasonCode = "unsupported_operation"
	// ReasonDisconnected is a connection or service that ended before the operation.
	ReasonDisconnected ProviderReasonCode = "disconnected"
	// ReasonCanceled is an operation canceled by its caller.
	ReasonCanceled ProviderReasonCode = "canceled"
	// ReasonQueryFailed is a bus query that failed.
	ReasonQueryFailed ProviderReasonCode = "query_failed"
	// ReasonNoDescriptorPassing is a connection that cannot carry the lease descriptor.
	ReasonNoDescriptorPassing ProviderReasonCode = "no_descriptor_passing"
	// ReasonNoApplicationID is a provider that refuses callers it cannot
	// attribute to an application.
	ReasonNoApplicationID ProviderReasonCode = "no_application_id"
	// ReasonOwnUserOverride is a login manager whose locks the holder's own
	// desktop overrides, with no session layer to stop that desktop.
	ReasonOwnUserOverride ProviderReasonCode = "own_user_override"
	// ReasonPlatform is a platform without an inhibition protocol.
	ReasonPlatform ProviderReasonCode = "platform_unsupported"
)

// ProviderReason is why one inhibition protocol cannot be used.
type ProviderReason struct {
	Provider string
	Code     ProviderReasonCode
	Reason   string
}

// UnavailableError reports that no inhibition protocol can be used, with each
// protocol's own reason.
type UnavailableError struct {
	Reasons []ProviderReason
	causes  []error
}

// Unwrap retains native causes for invocation-time classification and cancellation.
func (e *UnavailableError) Unwrap() []error { return e.causes }

func (e *UnavailableError) Error() string {
	if len(e.Reasons) == 0 {
		return "sleep inhibition is unavailable on this platform"
	}
	parts := make([]string, 0, len(e.Reasons))
	for _, reason := range e.Reasons {
		parts = append(parts, reason.Provider+": "+reason.Reason)
	}
	return "no sleep inhibition provider is available (" + strings.Join(parts, "; ") + ")"
}

// Status is the live state shown in Settings.
type Status struct {
	Enabled         bool
	Supported       bool
	Inhibiting      bool
	ActiveWorkCount int
	LastError       string
	// Provider is the protocol behind the held assertion; empty when none is held.
	Provider string
	// Unavailable is why no assertion can be requested; empty when Supported.
	Unavailable string
}

// Controller holds one assertion while work is active.
type Controller struct {
	mu          sync.Mutex
	inhibitor   Inhibitor
	enabled     bool
	active      map[string]struct{}
	ctx         context.Context
	cancel      context.CancelFunc
	snapshots   chan chan Status
	running     bool
	check       bool
	known       bool
	unavailable string
	provider    string
	lastError   string
	retryDelay  time.Duration
	closed      bool
	done        chan struct{}
	closeErr    error
}

// New creates the platform controller.
func New(enabled bool) *Controller {
	return NewWithInhibitor(enabled, platformInhibitor{})
}

// NewWithInhibitor creates a controller for the supplied platform.
func NewWithInhibitor(enabled bool, inhibitor Inhibitor) *Controller {
	return &Controller{
		snapshots:  make(chan chan Status),
		inhibitor:  inhibitor,
		enabled:    enabled,
		active:     make(map[string]struct{}),
		done:       make(chan struct{}),
		retryDelay: retryDelay,
	}
}

// SetEnabled applies the device preference immediately.
func (c *Controller) SetEnabled(enabled bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed || c.enabled == enabled {
		c.mu.Unlock()
		return
	}
	c.enabled = enabled
	c.requestLocked(true)
	c.mu.Unlock()
}

// SetActive applies one idempotent structured work edge.
func (c *Controller) SetActive(key string, active bool) {
	if c == nil || strings.TrimSpace(key) == "" {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	wasActive := len(c.active) > 0
	if active {
		c.active[key] = struct{}{}
	} else {
		delete(c.active, key)
	}
	if c.enabled && wasActive != (len(c.active) > 0) {
		c.requestLocked(!wasActive)
	}
	c.mu.Unlock()
}

// ObserveActivity consumes host activity edges.
func (c *Controller) ObserveActivity(ev api.ActivityEvent) {
	c.setStructuredActive("activity:", ev.ActivityID, ev.Status == api.ActivityStatusActive)
}

// ObserveTurnClock consumes session-tree clock edges.
func (c *Controller) ObserveTurnClock(ev api.TurnClock) {
	c.setStructuredActive("turn:", ev.SessionID, ev.Running)
}

// ObserveDelivered consumes committed worker and scan edges.
func (c *Controller) ObserveDelivered(topic api.EventTopic, data json.RawMessage) error {
	switch topic {
	case api.EventTopicWorker:
		var ev api.WorkerEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("decode worker activity: %w", err)
		}
		c.setStructuredActive("worker:", ev.WorkerID, ev.Status == api.WorkerStatusPending || ev.Status == api.WorkerStatusRunning)
	case api.EventTopicScan:
		var ev api.CodeScanEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return fmt.Errorf("decode scan activity: %w", err)
		}
		c.setStructuredActive("scan:", ev.ScanID, ev.Status == api.CodeScanStatusPending || ev.Status == api.CodeScanStatusRunning)
	case api.EventTopicSession, api.EventTopicMessage, api.EventTopicCheckpoint, api.EventTopicBoard,
		api.EventTopicCost, api.EventTopicLLM, api.EventTopicContinuationNotice, api.EventTopicContinuation,
		api.EventTopicActivity, api.EventTopicOAR, api.EventTopicProviders, api.EventTopicModelPolicy,
		api.EventTopicSettings, api.EventTopicWorkflow, api.EventTopicGrounding, api.EventTopicFindings,
		api.EventTopicProgress, api.EventTopicQueue, api.EventTopicProject, api.EventTopicProjectBackground,
		api.EventTopicProcess, api.EventTopicPreview, api.EventTopicAttention, api.EventTopicCLIOpen,
		api.EventTopicSourceChanged, api.EventTopicSourceOperation, api.EventTopicSourceIndex,
		api.EventTopicFileBriefing, api.EventTopicBriefing, api.EventTopicArtifact, api.EventTopicAgentPresence,
		api.EventTopicEditorDocument, api.EventTopicPreflight, api.EventTopicTurnClock, api.EventTopicTurnLoad,
		api.EventTopicChatVault, api.EventTopicSourceView, api.EventTopicWatchUpdated, api.EventTopicWatchRunUpdated:
	default:
	}
	return nil
}

func (c *Controller) setStructuredActive(prefix, id string, active bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	c.SetActive(prefix+id, active)
}

// Snapshot returns a coherent live status.
func (c *Controller) Snapshot() Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	if !c.running {
		c.requestLocked(false)
	}
	c.mu.Unlock()
	for {
		reply := make(chan Status, 1)
		select {
		case <-c.done:
			c.mu.Lock()
			status := c.statusLocked()
			c.mu.Unlock()
			return status
		case c.snapshots <- reply:
			if status, current := <-reply; current {
				return status
			}
		}
	}
}

func (c *Controller) statusLocked() Status {
	return Status{
		Enabled:         c.enabled,
		Supported:       c.known && c.unavailable == "",
		Unavailable:     c.unavailable,
		Inhibiting:      c.provider != "",
		Provider:        c.provider,
		ActiveWorkCount: len(c.active),
		LastError:       c.lastError,
	}
}

// requestLocked invalidates all work belonging to the previous demand.
func (c *Controller) requestLocked(check bool) {
	if c.cancel != nil {
		c.cancel()
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.check = c.check || check
	if !c.running {
		c.running = true
		go c.run()
	}
}

// Close releases the assertion held by this controller.
func (c *Controller) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.requestLocked(false)
	}
	c.mu.Unlock()
	<-c.done
	return c.closeErr
}
