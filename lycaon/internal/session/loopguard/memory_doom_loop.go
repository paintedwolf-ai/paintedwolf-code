package loopguard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type responseCounts struct {
	count       int
	lastCode    string
	sameCodeRun int
}

type doomLoopState struct {
	responseCounts
	responseID     string
	beforeResponse responseCounts
	// seenEffectSeq is the session effect sequence at this bucket's last attempt.
	seenEffectSeq  int64
	readDocumentID string
}

// sessionEffects tracks consecutive effectful calls. Read-only calls preserve the count.
type sessionEffects struct {
	// seq counts effectful invocations in this session.
	seq int64
	// key is the doom-loop key of the most recent effectful invocation.
	key string
}

// MemoryDoomLoopGuard keeps bounded per-session counters in memory.
type MemoryDoomLoopGuard struct {
	mu              sync.RWMutex
	reviewIntent    func(context.Context, string) (string, error)
	progressState   func(context.Context, string) (progress.PrerequisiteState, error)
	intents         scopedstore.LRU[string]
	responseIntents scopedstore.LRU[string]
	// pageTarget groups live handles by target; unresolved handles retain their ids.
	pageTarget func(sessionID, pageID string) string
	// states counts responses with identical invocations per session.
	states scopedstore.LRU[map[string]*doomLoopState]
	// fruitless groups empty searches by question across scope changes.
	fruitless scopedstore.LRU[map[string]int]
	// codeRuns counts rejected responses by tool and code across argument changes,
	// since the tool last succeeded.
	codeRuns scopedstore.LRU[map[string]rejectedResponses]
	// lastSuccessResponse records the responseID of the latest successful call per tool.
	lastSuccessResponse scopedstore.LRU[map[string]string]
	// effects distinguishes repetition from calls made after another mutation.
	effects scopedstore.LRU[sessionEffects]
}

// NewMemoryDoomLoopGuard starts with empty counters.
func NewMemoryDoomLoopGuard() *MemoryDoomLoopGuard {
	return &MemoryDoomLoopGuard{}
}

// SetPageTargetResolver wires live-page id → target resolution for fingerprints.
func (g *MemoryDoomLoopGuard) SetPageTargetResolver(fn func(sessionID, pageID string) string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pageTarget = fn
}

func (g *MemoryDoomLoopGuard) resolvePageTarget(sessionID, pageID string) string {
	if g == nil {
		return ""
	}
	g.mu.RLock()
	fn := g.pageTarget
	g.mu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn(sessionID, pageID)
}

// doomLoopKey is the repeat identity of one call within one session.
func (g *MemoryDoomLoopGuard) doomLoopKey(sessionID, tool string, args map[string]any) (identitykey.Key, error) {
	finger := doomLoopFingerprintArgs(tool, args)
	if target, ok := doomLoopPageTargetArg(tool, args, func(pageID string) string {
		return g.resolvePageTarget(sessionID, pageID)
	}); ok {
		// Copy: the default fingerprint branch hands back the caller's own args map.
		swapped := make(map[string]any, len(finger)+1)
		for k, v := range finger {
			if k == "id" {
				continue
			}
			swapped[k] = v
		}
		swapped["page_target"] = target
		finger = swapped
	}
	b, err := json.Marshal(finger)
	if err != nil {
		return "", err
	}
	tool = strings.ToLower(strings.TrimSpace(tool))
	key, err := identitykey.Of(sessionID, tool)
	if err != nil {
		return "", err
	}
	payload := append([]byte(tool), 0)
	payload = append(payload, b...)
	sum := sha256.Sum256(payload)
	return key.With(fmt.Sprintf("%x", sum[:8])), nil
}

// Check blocks repeated identical calls or consecutive rejects sharing a code.
func (g *MemoryDoomLoopGuard) Check(ctx context.Context, sessionID, responseID, tool string, args map[string]any, offered bool, reads *tools.AgentReadBases) (allowed bool, count int, repeatedCode string, err error) {
	if err := ctx.Err(); err != nil {
		return false, 0, "", err
	}
	if strings.EqualFold(strings.TrimSpace(tool), toolcontract.ToolTerminalSend) {
		return true, 0, "", nil
	}
	if err := g.refreshReviewIntent(ctx, sessionID); err != nil {
		return false, 0, "", err
	}
	identity, err := g.doomLoopKey(sessionID, tool, args)
	key := identity.String()
	if err != nil {
		return false, 0, "", err
	}
	resolvedProgressCode, err := g.resolvedProgressPrerequisite(ctx, sessionID, key)
	if err != nil {
		return false, 0, "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if intent, known := g.intents.Load(sessionID); known {
		g.responseIntents.Store(sessionID+"\x00"+responseID, intent)
	}
	sess, _ := g.states.Load(sessionID)
	st := sess[key]
	if st != nil {
		resolved := st.lastCode == policycode.ToolNotOffered.String() && offered ||
			resolvedProgressCode != "" && st.lastCode == resolvedProgressCode
		if st.lastCode == policycode.EditorDocumentReadRequired.String() && st.readDocumentID != "" {
			_, resolved = reads.Basis(st.readDocumentID)
		}
		if resolved {
			delete(sess, key)
			st = nil
		}
	}
	if st == nil {
		return true, 0, "", nil
	}
	if g.supersededLocked(sessionID, key, st) {
		return true, 0, "", nil
	}
	counts := st.responseCounts
	if st.responseID == responseID {
		counts = st.beforeResponse
	}
	if counts.lastCode != "" && counts.sameCodeRun >= DoomLoopMaxSameCodeRejects {
		return false, counts.count, counts.lastCode, nil
	}
	return counts.count < DoomLoopMaxAttempts, counts.count, "", nil
}

func (g *MemoryDoomLoopGuard) supersededLocked(sessionID, key string, st *doomLoopState) bool {
	effects, _ := g.effects.Load(sessionID)
	return effects.seq > st.seenEffectSeq && effects.key != key
}

// RecordAttempt tracks responses; mutated marks an effect that renews repetition context.
func (g *MemoryDoomLoopGuard) RecordAttempt(
	ctx context.Context,
	sessionID, responseID, tool string,
	args map[string]any,
	failure *api.InvocationFailure,
	mutated bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(responseID) == "" {
		return fmt.Errorf("record tool attempt: response id required")
	}
	if strings.EqualFold(strings.TrimSpace(tool), toolcontract.ToolTerminalSend) {
		if mutated && failure == nil {
			g.mu.Lock()
			effects, _ := g.effects.Load(sessionID)
			effects.seq++
			effects.key = toolcontract.ToolTerminalSend
			g.effects.Store(sessionID, effects)
			g.mu.Unlock()
		}
		return nil
	}
	if err := g.refreshReviewIntent(ctx, sessionID); err != nil {
		return err
	}
	identity, err := g.doomLoopKey(sessionID, tool, args)
	key := identity.String()
	if err != nil {
		return err
	}
	rejectCode := ""
	if failure != nil {
		rejectCode = strings.TrimSpace(failure.Code)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	// An older response cannot rebuild counters after fresh direction.
	if admitted, known := g.responseIntents.Load(sessionID + "\x00" + responseID); known {
		current, _ := g.intents.Load(sessionID)
		if admitted != current {
			return nil
		}
	}
	sess, ok := g.states.Load(sessionID)
	if !ok || sess == nil {
		sess = make(map[string]*doomLoopState)
	}
	st := sess[key]
	if st == nil {
		st = &doomLoopState{}
		sess[key] = st
	}
	g.states.Store(sessionID, sess)
	if failure == nil {
		g.endCodeRunsLocked(sessionID, responseID, tool)
	}
	g.recordCodeRejectLocked(sessionID, responseID, tool, rejectCode)
	if g.supersededLocked(sessionID, key, st) {
		*st = doomLoopState{}
	}
	effects, _ := g.effects.Load(sessionID)
	st.seenEffectSeq = effects.seq
	if mutated {
		effects.seq++
		effects.key = key
		st.seenEffectSeq = effects.seq
		g.effects.Store(sessionID, effects)
	}
	ignoredSuccess := st.responseID == responseID && rejectCode == ""
	st.recordResponse(responseID, rejectCode)
	if ignoredSuccess {
		return nil
	}
	st.readDocumentID = ""
	if rejectCode == policycode.EditorDocumentReadRequired.String() && failure != nil {
		st.readDocumentID, _ = failure.Details["document_id"].(string)
	}
	return nil
}

// Calls in one response cannot react to each other's feedback.
func (st *doomLoopState) recordResponse(responseID, rejectCode string) {
	if st.responseID != responseID {
		st.beforeResponse = st.responseCounts
		st.responseID = responseID
		st.count++
	} else if rejectCode == "" {
		return
	}
	switch rejectCode {
	case "":
		st.sameCodeRun = 0
	case st.beforeResponse.lastCode:
		st.sameCodeRun = st.beforeResponse.sameCodeRun + 1
	default:
		st.sameCodeRun = 1
	}
	st.lastCode = rejectCode
}

// doomLoopCodeKey identifies one tool's rejections under one structured Code.
func doomLoopCodeKey(tool, code string) string {
	return strings.ToLower(strings.TrimSpace(tool)) + "\x00" + strings.TrimSpace(code)
}

// CodeRejectResponses counts rejected responses with no success in between, up to the
// escalation threshold.
func (g *MemoryDoomLoopGuard) CodeRejectResponses(sessionID, tool, code string) int {
	if g == nil || strings.TrimSpace(code) == "" {
		return 0
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	totals, _ := g.codeRuns.Load(sessionID)
	return len(totals[doomLoopCodeKey(tool, code)])
}

// CodeRejectSameResponseSuccess reports whether any of the counted rejected
// responses for (tool, code) also contained a successful call of tool.
func (g *MemoryDoomLoopGuard) CodeRejectSameResponseSuccess(sessionID, tool, code string) bool {
	if g == nil || strings.TrimSpace(code) == "" {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	totals, _ := g.codeRuns.Load(sessionID)
	for _, hadSuccess := range totals[doomLoopCodeKey(tool, code)] {
		if hadSuccess {
			return true
		}
	}
	return false
}

type rejectedResponses map[string]bool

// endCodeRunsLocked ends the tool's runs at a success: the rejections before it were
// worked out. Those of the same response stay, since its calls cannot react to each
// other, and are marked as having a same-response success. Caller holds mu.
func (g *MemoryDoomLoopGuard) endCodeRunsLocked(sessionID, responseID, tool string) {
	toolKey := strings.ToLower(strings.TrimSpace(tool))
	if responseID != "" {
		last, ok := g.lastSuccessResponse.Load(sessionID)
		if !ok || last == nil {
			last = make(map[string]string)
		}
		last[toolKey] = responseID
		g.lastSuccessResponse.Store(sessionID, last)
	}
	totals, _ := g.codeRuns.Load(sessionID)
	for run, responses := range totals {
		if !strings.HasPrefix(run, doomLoopCodeKey(tool, "")) {
			continue
		}
		maps.DeleteFunc(responses, func(response string, _ bool) bool { return response != responseID })
		if _, kept := responses[responseID]; kept {
			responses[responseID] = true
		}
		if len(responses) == 0 {
			delete(totals, run)
		}
	}
}

// Each response contributes once per tool and code. Caller holds mu.
func (g *MemoryDoomLoopGuard) recordCodeRejectLocked(sessionID, responseID, tool, code string) {
	if strings.TrimSpace(code) == "" {
		return
	}
	totals, ok := g.codeRuns.Load(sessionID)
	if !ok || totals == nil {
		totals = make(map[string]rejectedResponses)
	}
	key := doomLoopCodeKey(tool, code)
	entry := totals[key]
	if len(entry) >= DoomLoopMaxCodeRepeats {
		return
	}
	if entry == nil {
		entry = make(rejectedResponses)
	}
	last, _ := g.lastSuccessResponse.Load(sessionID)
	sameSuccess := responseID != "" && last[strings.ToLower(strings.TrimSpace(tool))] == responseID
	if entry[responseID] || sameSuccess {
		entry[responseID] = true
	} else {
		entry[responseID] = false
	}
	totals[key] = entry
	g.codeRuns.Store(sessionID, totals)
}

// RecordSearchOutcome counts fruitless searches by question, excluding scope changes.
func (g *MemoryDoomLoopGuard) RecordSearchOutcome(ctx context.Context, sessionID, tool string, args map[string]any, foundMaterial bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	question, ok := doomLoopQuestionKey(tool, args)
	if !ok {
		return 0, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	runs, ok := g.fruitless.Load(sessionID)
	if !ok || runs == nil {
		runs = make(map[string]int)
	}
	if foundMaterial {
		delete(runs, question)
		g.fruitless.Store(sessionID, runs)
		return 0, nil
	}
	runs[question]++
	g.fruitless.Store(sessionID, runs)
	return runs[question], nil
}

// FruitlessSearchRun reads the question's current count without recording an attempt.
func (g *MemoryDoomLoopGuard) FruitlessSearchRun(sessionID, tool string, args map[string]any) int {
	question, ok := doomLoopQuestionKey(tool, args)
	if !ok {
		return 0
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	runs, _ := g.fruitless.Load(sessionID)
	return runs[question]
}
