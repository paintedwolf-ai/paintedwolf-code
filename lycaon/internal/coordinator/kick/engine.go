package kick

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

type kickEngineConfig struct {
	engine prompts.PromptTemplateEngine
}

// QueuePendingGuidance queues guidance by structured identity.
func (k *KickEngine) QueuePendingGuidance(sessionID, text string, feedback api.ToolFeedback) {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(text) == "" || strings.TrimSpace(feedback.Code) == "" {
		return
	}
	k.sessionKickQueue(sessionID).push(kickQueueItem{
		kickID: api.RepairSignal(feedback), nudge: strings.TrimSpace(text),
	})
}

var defaultStemHints atomic.Pointer[StemHintResolver]

// SetDefaultStemHintResolver installs the process-wide fallback stem hint
// resolver for KickEngine instances without an explicit bus binding.
func SetDefaultStemHintResolver(fn StemHintResolver) {
	if fn == nil {
		defaultStemHints.Store(nil)
		return
	}
	defaultStemHints.Store(&fn)
}

// KickEngine queues coordinator and worker nudges.
type RootRows func(context.Context, string, string, map[string]any)

func (k *KickEngine) SetRootRows(f RootRows) { k.rootRows.Store(&f) }
func (k *KickEngine) refreshRootRows(ctx context.Context, sid, id string, reader prompts.Reader, data map[string]any) {
	if id == "coordinator-roots-changed" {
		if f := k.rootRows.Load(); f != nil && *f != nil {
			(*f)(ctx, sid, reader.ProfileID(), data)
		}
	}
}

type KickEngine struct {
	rootRows     atomic.Pointer[RootRows]
	cfg          atomic.Pointer[kickEngineConfig]
	stemHints    atomic.Pointer[StemHintResolver]
	kickQueues   sync.Map // sessionID -> *sessionKickQueue
	policyQueues sync.Map // sessionID -> *policyQueue
	nextLease    atomic.Uint64
}

// SetPromptEngine installs kick rendering.
func (k *KickEngine) SetPromptEngine(engine prompts.PromptTemplateEngine) {
	if k == nil {
		return
	}
	k.cfg.Store(&kickEngineConfig{engine: engine})
}

// SetStemHintResolver installs the fallback hint resolver for stem-only queued kicks.
func (k *KickEngine) SetStemHintResolver(fn StemHintResolver) {
	if k == nil {
		return
	}
	if fn == nil {
		k.stemHints.Store(nil)
		return
	}
	k.stemHints.Store(&fn)
}

// config returns the current rendering configuration.
func (k *KickEngine) config() kickEngineConfig {
	if k == nil {
		return kickEngineConfig{}
	}
	if c := k.cfg.Load(); c != nil {
		return *c
	}
	return kickEngineConfig{}
}

// QueuePendingText queues rendered guidance for the next prompt.
func (k *KickEngine) QueuePendingText(sessionID, text, kickID string) {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(text) == "" || strings.TrimSpace(kickID) == "" {
		return
	}
	k.sessionKickQueue(sessionID).push(kickQueueItem{kickID: strings.TrimSpace(kickID), nudge: strings.TrimSpace(text)})
}

// QueueDeferred queues a template for prompt-time rendering.
func (k *KickEngine) QueueDeferred(sessionID, templateID string, opts ...KickOption) {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(templateID) == "" {
		return
	}
	var meta kickMeta
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	k.sessionKickQueue(sessionID).push(kickQueueItem{
		kickID:   strings.TrimSpace(templateID),
		subject:  meta.subject,
		deferred: true,
		meta:     cloneKickMeta(meta),
		batchSeq: meta.batchSeq,
		hasSeq:   meta.batchSeqSet,
	})
}

// QueueDeferredLatest replaces older guidance in the same lifecycle.
func (k *KickEngine) QueueDeferredLatest(sessionID, latestKey, templateID string, opts ...KickOption) {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(latestKey) == "" || strings.TrimSpace(templateID) == "" {
		return
	}
	var meta kickMeta
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	k.sessionKickQueue(sessionID).pushLatest(kickQueueItem{
		kickID: strings.TrimSpace(templateID), subject: meta.subject, latestKey: strings.TrimSpace(latestKey),
		deferred: true, meta: cloneKickMeta(meta), batchSeq: meta.batchSeq, hasSeq: meta.batchSeqSet,
	}, &k.nextLease)
}

// DropPendingKicksForBatchSeq removes one batch's kicks.
func (k *KickEngine) DropPendingKicksForBatchSeq(sessionID string, batchSeq int) {
	if k == nil || strings.TrimSpace(sessionID) == "" || batchSeq <= 0 {
		return
	}
	k.sessionKickQueue(sessionID).dropForBatchSeq(batchSeq)
}

// DropPendingKicksBeforeBatchSeq removes stale batch kicks.
func (k *KickEngine) DropPendingKicksBeforeBatchSeq(sessionID string, liveSeq int) {
	if k == nil || strings.TrimSpace(sessionID) == "" || liveSeq <= 0 {
		return
	}
	k.sessionKickQueue(sessionID).dropBeforeBatchSeq(liveSeq)
}

// DropKickID removes matching queued and staged kicks.
func (k *KickEngine) DropKickID(sessionID, kickID string) {
	if k == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	kickID = strings.TrimSpace(kickID)
	if sessionID == "" || kickID == "" {
		return
	}
	k.sessionKickQueue(sessionID).dropKickID(kickID)
}

// DropKickSubject removes queued and staged kicks matching both kickID and subject.
func (k *KickEngine) DropKickSubject(sessionID, kickID, subject string) bool {
	if k == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	kickID = strings.TrimSpace(kickID)
	subject = strings.TrimSpace(subject)
	if sessionID == "" || kickID == "" || subject == "" {
		return false
	}
	return k.sessionKickQueue(sessionID).dropKickSubject(kickID, subject)
}

// ClearPending drops queued and staged kicks.
func (k *KickEngine) ClearPending(sessionID string) {
	if k == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	k.sessionKickQueue(sessionID).clear()
	k.policyQueue(sessionID).clear()
}

// ForgetSession removes the session queue entry.
func (k *KickEngine) ForgetSession(sessionID string) {
	if k == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	k.kickQueues.Delete(sessionID)
	k.policyQueues.Delete(sessionID)
}

// HasQueuedKick reports whether guidance with this id is staged or queued and
// has not yet been rendered into a turn.
func (k *KickEngine) HasQueuedKick(sessionID, kickID string) bool {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(kickID) == "" {
		return false
	}
	return k.sessionKickQueue(sessionID).has(strings.TrimSpace(kickID))
}

// PeekPendingKickID returns the next kick identifier.
func (k *KickEngine) PeekPendingKickID(sessionID string) (string, bool) {
	if k == nil {
		return "", false
	}
	item, ok := k.sessionKickQueue(sessionID).peek()
	return item.kickID, ok && item.kickID != ""
}

// TakePendingKickIDUnless stages the next kick skip does not drop.
func (k *KickEngine) TakePendingKickIDUnless(sessionID string, skip KickSkip) string {
	if k == nil {
		return ""
	}
	return k.sessionKickQueue(sessionID).stage(skip, &k.nextLease)
}

// StagedSubject returns the subject of the currently staged kick, if any.
func (k *KickEngine) StagedSubject(sessionID string) string {
	if k == nil || strings.TrimSpace(sessionID) == "" {
		return ""
	}
	item := k.sessionKickQueue(sessionID).stagedItem()
	if item == nil {
		return ""
	}
	return item.subject
}

// PendingKickIDsUnless drops the kicks skip reports and lists the rest in
// the order a turn delivers them.
func (k *KickEngine) PendingKickIDsUnless(sessionID string, skip KickSkip) []string {
	if k == nil || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	return k.sessionKickQueue(sessionID).prune(skip)
}

// RenderPendingNudge renders a staged nudge and returns its lease.
func (k *KickEngine) RenderPendingNudge(ctx context.Context, sessionID string, live CoordinatorKickRenderContext) (string, uint64, bool, error) {
	rendered, lease, ok, err := k.RenderPendingNudgeParts(ctx, sessionID, live)
	return rendered.Text, lease, ok, err
}

// RenderedKick carries rendered kick prose and optional typed ContentParts
// separating one-decision instructions from attributed worker result data.
type RenderedKick struct {
	Text  string
	Parts []api.MessageContentPart
}

// RenderPendingNudgeParts renders the staged kick as typed parts in the layout
// its catalog entry declares. Every staged kick renders through this path.
func (k *KickEngine) RenderPendingNudgeParts(
	ctx context.Context,
	sessionID string,
	live CoordinatorKickRenderContext,
) (RenderedKick, uint64, bool, error) {
	if k == nil {
		return RenderedKick{}, 0, false, nil
	}
	queue := k.sessionKickQueue(sessionID)
	item := queue.stagedItem()
	if item == nil {
		return RenderedKick{}, 0, false, nil
	}
	if item.observed() {
		queue.dropStaged(item)
		return RenderedKick{}, 0, false, nil
	}
	if !item.deferred {
		if item.nudge == "" {
			return RenderedKick{}, item.lease, false, nil
		}
		return instructionKick(item.nudge), item.lease, true, nil
	}
	if item.hasSeq && live.BatchSeq > 0 && item.batchSeq > 0 && item.batchSeq < live.BatchSeq {
		queue.dropStaged(item)
		return RenderedKick{}, 0, false, nil
	}
	rendered, err := renderKickParts(item.kickID, item.meta, live, func(live CoordinatorKickRenderContext) (string, error) {
		if item.eager {
			return k.renderEagerKick(ctx, sessionID, item.kickID, item.meta, item.eagerData, live.Reader, live.splitPartsDelim)
		}
		return k.renderCoordinatorKick(ctx, sessionID, item.kickID, item.meta, live)
	})
	if err != nil {
		return RenderedKick{}, 0, false, err
	}
	return rendered, item.lease, true, nil
}

// renderKickParts renders a kick in the layout its catalog entry declares.
func renderKickParts(kickID string, meta kickMeta, live CoordinatorKickRenderContext, render func(CoordinatorKickRenderContext) (string, error)) (RenderedKick, error) {
	// A kick with no reader renders its host marker, which carries no data.
	layout := meta.renderTarget.parts
	if !live.Reader.Valid() {
		layout = PartsInstruction
	}
	if layout == PartsInstructionThenWorkerData {
		live.splitPartsDelim = kickPartBoundary
	}
	raw, err := render(live)
	if err != nil {
		return RenderedKick{}, err
	}
	return kickParts(kickID, raw, layout)
}

// kickPartBoundary separates a kick's instruction from its worker data.
const kickPartBoundary = "\x1ePW_KICK_PART_SPLIT\x1e"

// HostMarker is what a kick reads as when nothing renders its copy.
func HostMarker(kickID string) RenderedKick { return instructionKick("[host:" + kickID + "]") }

func instructionKick(text string) RenderedKick {
	return RenderedKick{Text: text, Parts: []api.MessageContentPart{{
		Content:   text,
		Origin:    api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted,
		Source:    api.ContentSourceKickInstruction,
	}}}
}

func kickParts(kickID, raw string, layout PartLayout) (RenderedKick, error) {
	switch layout {
	case PartsInstruction:
		text := strings.TrimSpace(raw)
		if text == "" {
			return RenderedKick{}, fmt.Errorf("kick %q rendered empty", kickID)
		}
		return instructionKick(text), nil
	case PartsInstructionThenWorkerData:
		instText, dataText, found := strings.Cut(raw, kickPartBoundary)
		if !found {
			return RenderedKick{}, fmt.Errorf("kick %q declares instruction and worker data parts but rendered no part boundary", kickID)
		}
		var rendered RenderedKick
		var sections []string
		if text := strings.TrimSpace(instText); text != "" {
			rendered.Parts = append(rendered.Parts, instructionKick(text).Parts...)
			sections = append(sections, text)
		}
		if text := strings.TrimSpace(dataText); text != "" {
			rendered.Parts = append(rendered.Parts, api.MessageContentPart{
				Content:   text,
				Origin:    api.MessageOriginHost,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierTrusted,
				Source:    api.ContentSourceWorkerResultData,
			})
			sections = append(sections, text)
		}
		if len(sections) == 0 {
			return RenderedKick{}, fmt.Errorf("kick %q rendered empty", kickID)
		}
		rendered.Text = strings.Join(sections, "\n\n")
		return rendered, nil
	default:
		return RenderedKick{}, fmt.Errorf("kick %q has undeclared part layout %d", kickID, layout)
	}
}

// HasLatest reports whether a kick is held under latestKey.
func (k *KickEngine) HasLatest(sessionID, latestKey string) bool {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(latestKey) == "" {
		return false
	}
	_, ok := k.sessionKickQueue(sessionID).latest(strings.TrimSpace(latestKey))
	return ok
}

// RenderLatest renders the kick held under latestKey wherever it waits,
// without disturbing the kick staged for the next turn start. A kick from an
// earlier coordinator batch is dropped unrendered. AckLatest consumes it.
func (k *KickEngine) RenderLatest(ctx context.Context, sessionID, latestKey string, live CoordinatorKickRenderContext) (kickID, text string, lease uint64, ok bool, err error) {
	if k == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(latestKey) == "" {
		return "", "", 0, false, nil
	}
	latestKey = strings.TrimSpace(latestKey)
	queue := k.sessionKickQueue(sessionID)
	item, found := queue.latest(latestKey)
	if !found {
		return "", "", 0, false, nil
	}
	if item.hasSeq && live.BatchSeq > 0 && item.batchSeq > 0 && item.batchSeq < live.BatchSeq {
		queue.dropLatest(latestKey, item.lease)
		return "", "", 0, false, nil
	}
	text, err = k.renderCoordinatorKick(ctx, sessionID, item.kickID, item.meta, live)
	if err != nil {
		return "", "", 0, false, err
	}
	if strings.TrimSpace(text) == "" {
		return "", "", 0, false, fmt.Errorf("kick %q rendered empty", item.kickID)
	}
	return item.kickID, strings.TrimSpace(text), item.lease, true, nil
}

// AckLatest consumes a kick RenderLatest rendered; a newer replacement stays.
func (k *KickEngine) AckLatest(sessionID, latestKey string, lease uint64) {
	if k == nil || strings.TrimSpace(sessionID) == "" || lease == 0 {
		return
	}
	k.sessionKickQueue(sessionID).dropLatest(strings.TrimSpace(latestKey), lease)
}

// AckPendingNudge consumes the matching rendered lease and returns its subject.
func (k *KickEngine) AckPendingNudge(sessionID string, lease uint64) string {
	if k == nil || strings.TrimSpace(sessionID) == "" || lease == 0 {
		return ""
	}
	return k.sessionKickQueue(sessionID).ack(lease)
}

// QueueEager stages worker-spawn data for rendering at the take boundary.
func (k *KickEngine) QueueEager(sessionID, templateID string, data map[string]string, opts ...KickOption) {
	if k == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return
	}
	var meta kickMeta
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	captured := make(map[string]string, len(data))
	for key, v := range data {
		captured[key] = v
	}
	item := kickQueueItem{
		kickID: templateID, deferred: true, eager: true, eagerData: captured, meta: cloneKickMeta(meta),
	}
	k.sessionKickQueue(sessionID).stageEager(item, &k.nextLease)
}

func (k *KickEngine) renderEagerKick(ctx context.Context, sessionID, templateID string, meta kickMeta, data map[string]string, reader prompts.Reader, partsDelim string) (string, error) {
	if text, handled, err := k.resolveHintTarget(ctx, sessionID, templateID, meta.renderTarget); handled {
		return text, err
	}
	cfg := k.config()
	if cfg.engine == nil {
		return "", fmt.Errorf("kick %q: prompt engine not configured", templateID)
	}
	if !reader.Valid() {
		return unreadKick(ctx, templateID), nil
	}
	vars := make(map[string]any, len(data)+1)
	for key, value := range data {
		vars[key] = value
	}
	if partsDelim != "" {
		vars["split_parts"] = partsDelim
	}
	k.refreshRootRows(ctx, sessionID, templateID, reader, vars)
	text, err := cfg.engine.RenderKick(ctx, reader, templateID, vars)
	if err != nil {
		return "", fmt.Errorf("render kick %q: %w", templateID, err)
	}
	return text, nil
}

func FormatKickRelativeAgo(now, t time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		d = -d
	}
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
