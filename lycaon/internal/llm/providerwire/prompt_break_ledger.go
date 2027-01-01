package providerwire

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	billingBucket5M      = "write_5m"
	billingBucket1H      = "write_1h"
	billingBucketUnknown = "unknown"

	attributionBasisProviderTotal = "provider_total"
)

// breakBaseline retains bounded digests and identities of the last committed
// foreground dispatch. No prompt text outlives the request.
type breakBaseline struct {
	sources        map[string]modelcall.PromptSourceEntry
	order          []string
	wireShape      map[string][sha256.Size]byte
	mergedBlocks   map[string][sha256.Size]byte
	maxHistoryOrd  int64
	maxHistoryIdx  int
	cacheNamespace string
	controlsDigest [sha256.Size]byte
}

func newBreakBaseline(entries []modelcall.PromptSourceEntry, wireBlocks []modelcall.WireBlockProvenance, namespace string, controls [sha256.Size]byte) breakBaseline {
	b := breakBaseline{
		sources:        make(map[string]modelcall.PromptSourceEntry, len(entries)),
		order:          make([]string, 0, len(entries)),
		wireShape:      wireShapeDigests(wireBlocks),
		mergedBlocks:   mergedBlockDigests(wireBlocks),
		maxHistoryIdx:  -1,
		cacheNamespace: namespace,
		controlsDigest: controls,
	}
	for _, entry := range entries {
		if _, dup := b.sources[entry.SourceID]; dup {
			continue
		}
		b.sources[entry.SourceID] = entry
		b.order = append(b.order, entry.SourceID)
		if entry.Tier == modelcall.PromptSourceTierHistory {
			if entry.OrdThrough > b.maxHistoryOrd {
				b.maxHistoryOrd = entry.OrdThrough
			}
			if entry.MessageIndex > b.maxHistoryIdx {
				b.maxHistoryIdx = entry.MessageIndex
			}
		}
	}
	return b
}

// wireShapeDigests hashes each source ID's adapter wire-block representation
// (section, split part count/index, provider-inserted flag, block digest) so
// adapter serialization drift is caught even if host ContentDigest is unchanged.
func wireShapeDigests(blocks []modelcall.WireBlockProvenance) map[string][sha256.Size]byte {
	if len(blocks) == 0 {
		return nil
	}
	type partFact struct {
		Section          modelcall.ModelInputKind
		Role             string
		PartIndex        int
		PartCount        int
		ProviderInserted bool
		Digest           [sha256.Size]byte
	}
	bySource := make(map[string][]partFact)
	for _, wb := range blocks {
		merged := len(wb.Sources) > 1
		for _, sp := range wb.Sources {
			if sp.SourceID == "" {
				continue
			}
			// Always retain the final serialized wire digest for single-source blocks
			// so adapter-only mutations in serialized text are always caught.
			// For merged multi-source blocks, use per-source FragmentDigest when set.
			digest := wb.ContentDigest
			if merged && sp.FragmentDigest != ([sha256.Size]byte{}) {
				digest = sp.FragmentDigest
			}
			bySource[sp.SourceID] = append(bySource[sp.SourceID], partFact{
				Section:          wb.Section,
				Role:             wb.Role,
				PartIndex:        sp.PartIndex,
				PartCount:        sp.PartCount,
				ProviderInserted: wb.ProviderInserted,
				Digest:           digest,
			})
		}
	}
	out := make(map[string][sha256.Size]byte, len(bySource))
	for id, parts := range bySource {
		raw, err := json.Marshal(parts)
		if err != nil {
			out[id] = sha256.Sum256([]byte("marshal_error:wire_shape:" + id + ":" + err.Error()))
			continue
		}
		out[id] = sha256.Sum256(raw)
	}
	return out
}

func mergedBlockKey(wb modelcall.WireBlockProvenance) string {
	return fmt.Sprintf("%s:%d:%d", wb.Section, wb.MessageIndex, wb.BlockIndex)
}

func mergedBlockDigests(blocks []modelcall.WireBlockProvenance) map[string][sha256.Size]byte {
	var out map[string][sha256.Size]byte
	for _, wb := range blocks {
		if len(wb.Sources) <= 1 || wb.ContentDigest == ([sha256.Size]byte{}) {
			continue
		}
		if out == nil {
			out = make(map[string][sha256.Size]byte)
		}
		out[mergedBlockKey(wb)] = wb.ContentDigest
	}
	return out
}

// resolveRequestProvenance returns the source entries, receipts, and wire
// blocks attached to req (or captured by the adapter), falling back to derived
// entries when a caller did not populate req.Provenance.
func resolveRequestProvenance(req modelcall.CompletionRequest) ([]modelcall.PromptSourceEntry, []modelcall.PromptChangeReceipt, []modelcall.WireBlockProvenance) {
	capProv := req.ControlCapture.Provenance()
	if capProv != nil && len(capProv.Sources) > 0 {
		return capProv.Sources, capProv.Receipts, capProv.WireBlocks
	}
	if req.Provenance != nil && len(req.Provenance.Sources) > 0 {
		wireBlocks := req.Provenance.WireBlocks
		if len(wireBlocks) == 0 && capProv != nil {
			wireBlocks = capProv.WireBlocks
		}
		return req.Provenance.Sources, req.Provenance.Receipts, wireBlocks
	}
	return deriveFallbackSources(req), nil, nil
}

func deriveFallbackSources(req modelcall.CompletionRequest) []modelcall.PromptSourceEntry {
	entries := make([]modelcall.PromptSourceEntry, 0, len(req.Tools)+len(req.Messages))
	for _, meta := range req.Tools {
		raw, err := json.Marshal(struct {
			Name, Description string
			Args              map[string]any
		}{meta.Name, meta.Description, meta.ArgsSchema})
		var dig [sha256.Size]byte
		if err != nil {
			dig = sha256.Sum256([]byte("marshal_error:tool:" + meta.Name + ":" + err.Error()))
		} else {
			dig = sha256.Sum256(raw)
		}
		entries = append(entries, modelcall.PromptSourceEntry{
			SourceID:      "tool:" + meta.Name,
			Tier:          modelcall.PromptSourceTierTools,
			RowKind:       "tool_schema",
			ContentDigest: dig,
			ByteLen:       len(raw),
			MessageIndex:  -1,
		})
	}
	// Only a history checkpoint makes messages cached history; an unmarked
	// request (a utility call) is standing preamble and new tail.
	standingEnd, historyEnd := SystemPreambleEnd(req.Messages), 0
	for i, m := range req.Messages {
		switch m.PromptCacheBreakpoint {
		case api.PromptCacheTierNone:
		case api.PromptCacheTierStanding:
			standingEnd = i + 1
		case api.PromptCacheTierHistory:
			historyEnd = i + 1
		}
	}
	if historyEnd < standingEnd {
		historyEnd = standingEnd
	}
	for i, m := range req.Messages {
		tier := modelcall.PromptSourceTierTail
		if i < standingEnd {
			tier = modelcall.PromptSourceTierStanding
		} else if i < historyEnd {
			tier = modelcall.PromptSourceTierHistory
		}
		raw, err := json.Marshal(struct {
			Role      api.MessageRole
			Content   string
			Calls     []api.ToolCall
			Result    *api.ToolResult
			Artifacts []string
			Reasoning *api.ModelReasoning
		}{m.Role, m.Content, cacheToolCalls(m.ToolCalls), cacheToolResult(m.ToolResult), m.ArtifactIDs, m.ModelReasoning})
		var msgDig [sha256.Size]byte
		if err != nil {
			msgDig = sha256.Sum256([]byte(fmt.Sprintf("marshal_error:msg:%d:%s", i, err.Error())))
		} else {
			msgDig = sha256.Sum256(raw)
		}
		entries = append(entries, modelcall.PromptSourceEntry{
			SourceID:        modelcall.MessageSourceID(tier, i, m),
			Tier:            tier,
			RowKind:         string(m.Role),
			OrdFrom:         m.Ord,
			OrdThrough:      m.Ord,
			ContentDigest:   msgDig,
			ByteLen:         len(raw),
			MessageIndex:    i,
			CacheBreakpoint: m.PromptCacheBreakpoint,
		})
	}
	return entries
}

// evaluateBreakLedger compares ALL surviving sources across ALL tiers against
// prev, validates each change against scoped receipts, and attributes physical
// written tokens with exact per-TTL conservation to the earliest invalidating
// final wire position.
func evaluateBreakLedger(
	prev breakBaseline,
	hasBaseline bool,
	curEntries []modelcall.PromptSourceEntry,
	receipts []modelcall.PromptChangeReceipt,
	wireBlocks []modelcall.WireBlockProvenance,
	policy providerprofile.PromptCachePolicy,
	namespace string,
	controlsChanged bool,
	isRefresh bool,
	expired bool,
	usage modelcall.TokenUsage,
) ([]observability.PromptCacheSemanticChange, []observability.PromptCachePhysicalWrite, int) {
	if !hasBaseline {
		return evaluateColdBaseline(curEntries, policy, isRefresh, usage)
	}

	var changes []observability.PromptCacheSemanticChange
	unattributed := 0
	curByID := make(map[string]modelcall.PromptSourceEntry, len(curEntries))
	curOrder := make([]string, 0, len(curEntries))
	changedIDs := make(map[string]bool)
	curWireShape := wireShapeDigests(wireBlocks)
	addedAtEnd := historyAddedAtEnd(prev, curEntries)

	// 1. Compare every current source against baseline (including all survivors),
	// detecting duplicate SourceIDs without silent map overwrite.
	for _, entry := range curEntries {
		if _, dup := curByID[entry.SourceID]; dup {
			unattributed++
			changes = append(changes, observability.PromptCacheSemanticChange{
				Tier:          string(entry.Tier),
				SourceID:      entry.SourceID,
				RowKind:       entry.RowKind,
				OrdFrom:       entry.OrdFrom,
				OrdThrough:    entry.OrdThrough,
				Cause:         observability.BreakCauseHostEdit,
				ReceiptReason: "duplicate_source_id",
				Unattributed:  true,
			})
			continue
		}
		curByID[entry.SourceID] = entry
		curOrder = append(curOrder, entry.SourceID)

		prior, existed := prev.sources[entry.SourceID]
		if existed {
			if !survivorChanged(prior, entry, prev.wireShape, curWireShape) {
				continue
			}
			ch := classifyChangedEntry(entry, receipts)
			if ch.Unattributed {
				unattributed++
			}
			changedIDs[entry.SourceID] = true
			changes = append(changes, ch)
			continue
		}
		ch := classifyAddedEntry(entry, prev, slices.Contains(addedAtEnd, entry.SourceID), receipts)
		if ch.Unattributed {
			unattributed++
		}
		changedIDs[entry.SourceID] = true
		changes = append(changes, ch)
	}

	// 2. Check relative order of all non-tail surviving SourceIDs independently
	// of insertions or removals.
	reorderChanges, reorderUnattr := detectSurvivorReorders(prev.order, curOrder, curByID, receipts, changedIDs)
	unattributed += reorderUnattr
	changes = append(changes, reorderChanges...)

	// 3. Check every baseline source that disappeared from current.
	curHistRev := currentTierRevision(curEntries, modelcall.PromptSourceTierHistory)
	for _, id := range prev.order {
		if _, stillPresent := curByID[id]; stillPresent {
			continue
		}
		prior := prev.sources[id]
		if prior.Tier == modelcall.PromptSourceTierTail {
			continue
		}
		transRev := curHistRev
		if prior.Tier != modelcall.PromptSourceTierHistory {
			transRev = currentTierRevision(curEntries, prior.Tier)
		}
		ch := classifyRemovedEntry(prior, receipts, transRev)
		if ch.Unattributed {
			unattributed++
		}
		changes = append(changes, ch)
	}

	// 3b. Detect unexplained wire drift on merged multi-source blocks.
	driftChanges, driftUnattr := detectMergedBlockDrift(prev, wireBlocks, changedIDs)
	unattributed += driftUnattr
	changes = append(changes, driftChanges...)

	wirePos := indexWirePositions(curEntries, prev, wireBlocks)
	slices.SortFunc(changes, func(a, b observability.PromptCacheSemanticChange) int {
		if c := cmp.Compare(wirePos[a.SourceID], wirePos[b.SourceID]); c != 0 {
			return c
		}
		return cmp.Compare(a.SourceID, b.SourceID)
	})
	for i := range changes {
		if changes[i].SourceID != "" && changes[i].SourceDigest == "" {
			changes[i].SourceDigest = shortSourceDigest(changes[i].SourceID)
		}
	}

	namespaceChanged := controlsChanged || (namespace != "" && prev.cacheNamespace != "" && namespace != prev.cacheNamespace)
	writes := attributePhysicalWrites(usage, policy, changes, curEntries, wirePos, namespaceChanged, isRefresh, expired)
	for i := range writes {
		if writes[i].BoundaryID != "" && writes[i].BoundaryDigest == "" {
			writes[i].BoundaryDigest = shortSourceDigest(writes[i].BoundaryID)
		}
	}
	return changes, writes, unattributed
}

func shortSourceDigest(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func survivorChanged(prior, cur modelcall.PromptSourceEntry, prevWire, curWire map[string][sha256.Size]byte) bool {
	if prior.ContentDigest != cur.ContentDigest {
		return true
	}
	if prior.Tier != cur.Tier || prior.OrdFrom != cur.OrdFrom || prior.OrdThrough != cur.OrdThrough {
		return true
	}
	if prior.Lineage != "" && cur.Lineage != "" && prior.Lineage != cur.Lineage {
		return true
	}
	if pw, okP := prevWire[cur.SourceID]; okP {
		if cw, okC := curWire[cur.SourceID]; okC && pw != cw {
			return true
		}
	}
	return false
}

// indexWirePositions maps each source ID to its earliest final wire position
// (0-based), preferring adapter WireBlocks and falling back to deterministic
// tier+message order when WireBlocks are absent.
func indexWirePositions(cur []modelcall.PromptSourceEntry, prev breakBaseline, blocks []modelcall.WireBlockProvenance) map[string]int {
	pos := make(map[string]int, len(cur)+len(prev.order))
	if len(blocks) > 0 {
		for idx, wb := range blocks {
			for _, sp := range wb.Sources {
				if sp.SourceID == "" {
					continue
				}
				if existing, ok := pos[sp.SourceID]; !ok || idx < existing {
					pos[sp.SourceID] = idx
				}
			}
		}
	}
	nextPos := len(blocks)
	for _, entry := range cur {
		if _, ok := pos[entry.SourceID]; !ok {
			pos[entry.SourceID] = nextPos
			nextPos++
		}
	}
	for i, id := range prev.order {
		if _, ok := pos[id]; !ok {
			// Removed sources keep their baseline prefix position relative to
			// surviving entries so an earlier removal still precedes later edits.
			pos[id] = i
		}
	}
	return pos
}

func classifyChangedEntry(entry modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt) observability.PromptCacheSemanticChange {
	if receipt, ok := findCoveringReceipt(entry, receipts); ok {
		return observability.PromptCacheSemanticChange{
			Tier:          string(entry.Tier),
			SourceID:      entry.SourceID,
			RowKind:       entry.RowKind,
			OrdFrom:       entry.OrdFrom,
			OrdThrough:    entry.OrdThrough,
			Cause:         observability.BreakCauseAuthorizedChange,
			ReceiptKind:   string(receipt.Kind),
			ReceiptReason: receipt.Reason,
		}
	}
	if entry.Tier == modelcall.PromptSourceTierTail {
		return observability.PromptCacheSemanticChange{
			Tier:     string(entry.Tier),
			SourceID: entry.SourceID,
			RowKind:  entry.RowKind,
			Cause:    observability.BreakCauseLawfulAppend,
		}
	}
	partial := hasPartialReceipt(entry, receipts)
	return observability.PromptCacheSemanticChange{
		Tier:           string(entry.Tier),
		SourceID:       entry.SourceID,
		RowKind:        entry.RowKind,
		OrdFrom:        entry.OrdFrom,
		OrdThrough:     entry.OrdThrough,
		Cause:          observability.BreakCauseHostEdit,
		Unattributed:   true,
		PartialReceipt: partial,
	}
}

// historyAddedAtEnd returns the history sources that stand behind every one the
// baseline had.
func historyAddedAtEnd(prev breakBaseline, cur []modelcall.PromptSourceEntry) []string {
	var sent []string
	for _, entry := range cur {
		if entry.Tier == modelcall.PromptSourceTierHistory {
			sent = append(sent, entry.SourceID)
		}
	}
	return modelcall.AddedAtEnd(sent, prev.sources)
}

func classifyAddedEntry(entry modelcall.PromptSourceEntry, prev breakBaseline, atEnd bool, receipts []modelcall.PromptChangeReceipt) observability.PromptCacheSemanticChange {
	if entry.Tier == modelcall.PromptSourceTierTail {
		return observability.PromptCacheSemanticChange{
			Tier:     string(entry.Tier),
			SourceID: entry.SourceID,
			RowKind:  entry.RowKind,
			Cause:    observability.BreakCauseLawfulAppend,
		}
	}
	if entry.Tier == modelcall.PromptSourceTierHistory {
		isTailAppend := atEnd || (entry.OrdFrom > 0 && entry.OrdFrom > prev.maxHistoryOrd) ||
			(entry.OrdFrom == 0 && entry.MessageIndex > prev.maxHistoryIdx)
		if isTailAppend {
			return observability.PromptCacheSemanticChange{
				Tier:       string(entry.Tier),
				SourceID:   entry.SourceID,
				RowKind:    entry.RowKind,
				OrdFrom:    entry.OrdFrom,
				OrdThrough: entry.OrdThrough,
				Cause:      observability.BreakCauseLawfulAppend,
			}
		}
	}
	if receipt, ok := findCoveringReceipt(entry, receipts); ok {
		return observability.PromptCacheSemanticChange{
			Tier:          string(entry.Tier),
			SourceID:      entry.SourceID,
			RowKind:       entry.RowKind,
			OrdFrom:       entry.OrdFrom,
			OrdThrough:    entry.OrdThrough,
			Cause:         observability.BreakCauseAuthorizedChange,
			ReceiptKind:   string(receipt.Kind),
			ReceiptReason: receipt.Reason,
		}
	}
	return observability.PromptCacheSemanticChange{
		Tier:         string(entry.Tier),
		SourceID:     entry.SourceID,
		RowKind:      entry.RowKind,
		OrdFrom:      entry.OrdFrom,
		OrdThrough:   entry.OrdThrough,
		Cause:        observability.BreakCauseHostEdit,
		Unattributed: true,
	}
}

func currentTierRevision(entries []modelcall.PromptSourceEntry, tier modelcall.PromptSourceTier) string {
	for _, e := range entries {
		if e.Tier == tier && e.Revision != "" {
			return e.Revision
		}
	}
	return ""
}

func classifyRemovedEntry(prior modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt, transitionRev string) observability.PromptCacheSemanticChange {
	if receipt, ok := findRemovalReceipt(prior, receipts, transitionRev); ok {
		return observability.PromptCacheSemanticChange{
			Tier:          string(prior.Tier),
			SourceID:      prior.SourceID,
			RowKind:       prior.RowKind,
			OrdFrom:       prior.OrdFrom,
			OrdThrough:    prior.OrdThrough,
			Cause:         observability.BreakCauseAuthorizedChange,
			ReceiptKind:   string(receipt.Kind),
			ReceiptReason: receipt.Reason,
		}
	}
	return observability.PromptCacheSemanticChange{
		Tier:         string(prior.Tier),
		SourceID:     prior.SourceID,
		RowKind:      prior.RowKind,
		OrdFrom:      prior.OrdFrom,
		OrdThrough:   prior.OrdThrough,
		Cause:        observability.BreakCauseHostEdit,
		Unattributed: true,
	}
}

func findRemovalReceipt(prior modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt, transitionRev string) (modelcall.PromptChangeReceipt, bool) {
	var best modelcall.PromptChangeReceipt
	found := false
	for _, r := range receipts {
		if !r.CoversRemoval(prior, transitionRev) {
			continue
		}
		if !found || compareReceipts(r, best) < 0 {
			best = r
			found = true
		}
	}
	return best, found
}

// findCoveringReceipt chooses deterministically among all matching receipts so
// reversing or permuting the receipt slice produces identical results.
func findCoveringReceipt(entry modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt) (modelcall.PromptChangeReceipt, bool) {
	var best modelcall.PromptChangeReceipt
	found := false
	for _, r := range receipts {
		if !r.Covers(entry) {
			continue
		}
		if !found || compareReceipts(r, best) < 0 {
			best = r
			found = true
		}
	}
	return best, found
}

func findReorderReceipt(entry modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt) (modelcall.PromptChangeReceipt, bool) {
	var best modelcall.PromptChangeReceipt
	found := false
	for _, r := range receipts {
		if !r.CoversReorder(entry) {
			continue
		}
		if !found || compareReceipts(r, best) < 0 {
			best = r
			found = true
		}
	}
	return best, found
}

func compareReceipts(a, b modelcall.PromptChangeReceipt) int {
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	if c := cmp.Compare(a.SourceID, b.SourceID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.OrdFrom, b.OrdFrom); c != 0 {
		return c
	}
	if c := cmp.Compare(a.OrdThrough, b.OrdThrough); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Reason, b.Reason); c != 0 {
		return c
	}
	return cmp.Compare(a.Revision, b.Revision)
}

func hasPartialReceipt(entry modelcall.PromptSourceEntry, receipts []modelcall.PromptChangeReceipt) bool {
	return slices.ContainsFunc(receipts, func(r modelcall.PromptChangeReceipt) bool {
		return r.PartiallyCovers(entry)
	})
}

type ttlBin struct {
	bucket string
	tokens int
}

// ttlWriteBins partitions CacheCreationInputTokens into exact disjoint TTL
// billing buckets (write_1h, write_5m, or unknown when tier data is absent).
func ttlWriteBins(usage modelcall.TokenUsage, policy providerprofile.PromptCachePolicy) []ttlBin {
	total := usage.CacheCreationInputTokens
	if total <= 0 {
		return nil
	}
	if usage.CacheCreation1HInputTokens > 0 {
		w1h := min(usage.CacheCreation1HInputTokens, total)
		w5m := total - w1h
		bins := make([]ttlBin, 0, 2)
		if w1h > 0 {
			bins = append(bins, ttlBin{bucket: billingBucket1H, tokens: w1h})
		}
		if w5m > 0 {
			bins = append(bins, ttlBin{bucket: billingBucket5M, tokens: w5m})
		}
		return bins
	}
	if !policy.Mode.Caches() {
		return []ttlBin{{bucket: billingBucketUnknown, tokens: total}}
	}
	return []ttlBin{{bucket: billingBucket5M, tokens: total}}
}

func expandTTLBins(usage modelcall.TokenUsage, policy providerprofile.PromptCachePolicy, tmpl observability.PromptCachePhysicalWrite) []observability.PromptCachePhysicalWrite {
	bins := ttlWriteBins(usage, policy)
	if len(bins) == 0 {
		return nil
	}
	out := make([]observability.PromptCachePhysicalWrite, len(bins))
	for i, b := range bins {
		w := tmpl
		w.Tokens = b.tokens
		w.BillingBucket = b.bucket
		out[i] = w
	}
	return out
}

func attributePhysicalWrites(
	usage modelcall.TokenUsage,
	policy providerprofile.PromptCachePolicy,
	changes []observability.PromptCacheSemanticChange,
	entries []modelcall.PromptSourceEntry,
	wirePos map[string]int,
	namespaceChanged, isRefresh, expired bool,
) []observability.PromptCachePhysicalWrite {
	if usage.CacheCreationInputTokens <= 0 {
		return nil
	}
	if isRefresh {
		return expandTTLBins(usage, policy, observability.PromptCachePhysicalWrite{
			Cause:            observability.BreakCauseRefreshMiss,
			AttributionBasis: attributionBasisProviderTotal,
		})
	}
	if namespaceChanged {
		return expandTTLBins(usage, policy, observability.PromptCachePhysicalWrite{
			Cause:            observability.BreakCauseNamespaceChange,
			BoundaryTier:     "controls",
			AttributionBasis: attributionBasisProviderTotal,
		})
	}
	bins := ttlWriteBins(usage, policy)
	if len(bins) == 0 {
		return nil
	}

	// Find the actual last written checkpoint position (overall and per-TTL
	// bucket) BEFORE selecting causal changes so an edit/append strictly after
	// a checkpoint can never be blamed for rewriting that earlier checkpoint.
	lastCheckpointPos, hasCheckpointBound := lastWrittenCheckpointPos(entries, wirePos)
	changedSet := make(map[string]bool, len(changes))
	for _, ch := range changes {
		changedSet[ch.SourceID] = true
	}

	out := make([]observability.PromptCachePhysicalWrite, 0, len(bins))
	for _, b := range bins {
		boundPos, hasBound := checkpointBoundForBucket(b.bucket, policy, entries, wirePos, lastCheckpointPos, hasCheckpointBound)

		// changes is already sorted by earliest final wire position. Select the
		// earliest causal change at or before this bin's written checkpoint bound.
		var earliest *observability.PromptCacheSemanticChange
		earliestPos := 0
		for i := range changes {
			p := wirePos[changes[i].SourceID]
			if hasBound && p > boundPos {
				continue
			}
			earliest = &changes[i]
			earliestPos = p
			break
		}
		if earliest == nil {
			cause := observability.BreakCauseUnknown
			if expired {
				cause = observability.BreakCauseExpiry
			}
			out = append(out, observability.PromptCachePhysicalWrite{
				Cause:            cause,
				Tokens:           b.tokens,
				BillingBucket:    b.bucket,
				AttributionBasis: attributionBasisProviderTotal,
			})
			continue
		}

		// Compute modeled post-boundary bytes strictly excluding unchanged read
		// prefixes before earliestPos and any unmarked suffix beyond boundPos.
		// Never infer token splits from bytes.
		boundaryBytes, downstreamBytes, downstreamBlocks := 0, 0, 0
		for _, entry := range entries {
			p := wirePos[entry.SourceID]
			if p < earliestPos {
				continue // unchanged read prefix
			}
			if hasBound && p > boundPos {
				continue // suffix beyond this bin's written checkpoint
			}
			if p == earliestPos {
				boundaryBytes += entry.ByteLen
				continue
			}
			if entry.Tier != modelcall.PromptSourceTierTail && !changedSet[entry.SourceID] {
				downstreamBytes += entry.ByteLen
				downstreamBlocks++
			}
		}

		out = append(out, observability.PromptCachePhysicalWrite{
			Cause:                     earliest.Cause,
			BoundaryTier:              earliest.Tier,
			BoundaryID:                earliest.SourceID,
			BoundaryPosition:          earliestPos,
			Tokens:                    b.tokens,
			BillingBucket:             b.bucket,
			AttributionBasis:          attributionBasisProviderTotal,
			ModeledBoundaryBytes:      boundaryBytes,
			ModeledDownstreamBytes:    downstreamBytes,
			DownstreamUnchangedBlocks: downstreamBlocks,
		})
	}
	return out
}

func checkpointBoundForBucket(
	bucket string,
	policy providerprofile.PromptCachePolicy,
	entries []modelcall.PromptSourceEntry,
	wirePos map[string]int,
	lastCheckpointPos int,
	hasCheckpointBound bool,
) (int, bool) {
	if !hasCheckpointBound {
		return -1, false
	}
	if bucket == billingBucket1H {
		last1H := -1
		for _, entry := range entries {
			if entry.CacheBreakpoint == api.PromptCacheTierNone {
				continue
			}
			if checkpointTierIs1H(entry.CacheBreakpoint, policy) {
				if p, ok := wirePos[entry.SourceID]; ok && p > last1H {
					last1H = p
				}
			}
		}
		if last1H >= 0 {
			return last1H, true
		}
	}
	return lastCheckpointPos, true
}

func checkpointTierIs1H(tier api.PromptCacheTier, policy providerprofile.PromptCachePolicy) bool {
	switch tier {
	case api.PromptCacheTierStanding:
		return policy.Lifetime.Standing.Duration() == time.Hour
	case api.PromptCacheTierHistory:
		return policy.Lifetime.History.Duration() == time.Hour
	default:
		return false
	}
}

func lastWrittenCheckpointPos(entries []modelcall.PromptSourceEntry, wirePos map[string]int) (int, bool) {
	last := -1
	for _, entry := range entries {
		if entry.CacheBreakpoint != api.PromptCacheTierNone {
			if p, ok := wirePos[entry.SourceID]; ok && p > last {
				last = p
			}
		}
	}
	return last, last >= 0
}

// ValidateBreakLedger checks that an observation accounts for every edit and token:
//   - No unattributed history edits.
//   - Physical write attributions conserve WrittenTokens and per-TTL Written1HTokens.
//   - Reported read + written tokens do not exceed inclusive InputTokens.
func ValidateBreakLedger(obs observability.PromptCacheObservation) error {
	for _, ch := range obs.SemanticChanges {
		if ch.Unattributed && ch.Tier == string(modelcall.PromptSourceTierHistory) {
			return fmt.Errorf("unattributed history edit on source %q (ord %d..%d, partial=%v)",
				ch.SourceID, ch.OrdFrom, ch.OrdThrough, ch.PartialReceipt)
		}
	}
	if obs.UsageReported && !obs.UsageIncomplete {
		if obs.Written1HTokens < 0 || obs.Written1HTokens > obs.WrittenTokens {
			return fmt.Errorf("invalid 1h write tokens %d for total written tokens %d",
				obs.Written1HTokens, obs.WrittenTokens)
		}
		sum, sum1H := 0, 0
		for _, w := range obs.PhysicalWrites {
			if w.Tokens < 0 {
				return fmt.Errorf("negative physical write attribution %d for cause %q", w.Tokens, w.Cause)
			}
			sum += w.Tokens
			if w.BillingBucket == billingBucket1H {
				sum1H += w.Tokens
			}
		}
		if sum != obs.WrittenTokens {
			return fmt.Errorf("physical write attribution total %d != written tokens %d", sum, obs.WrittenTokens)
		}
		if sum1H != obs.Written1HTokens {
			return fmt.Errorf("physical write 1h attribution total %d != written 1h tokens %d", sum1H, obs.Written1HTokens)
		}
		if obs.InputTokens > 0 && obs.ReadTokens+obs.WrittenTokens > obs.InputTokens {
			return fmt.Errorf("cache read (%d) + written (%d) exceeds input tokens (%d)",
				obs.ReadTokens, obs.WrittenTokens, obs.InputTokens)
		}
	}
	return nil
}

// cacheNamespaceKey constructs the opaque cache namespace tuple from route,
// model, scope, and effective controls.
func cacheNamespaceKey(scope observability.PromptCacheScope, req modelcall.CompletionRequest, policy providerprofile.PromptCachePolicy) string {
	if req.Provenance != nil && strings.TrimSpace(req.Provenance.CacheNamespace) != "" {
		return strings.TrimSpace(req.Provenance.CacheNamespace)
	}
	if strings.TrimSpace(scope.CacheNamespace) != "" {
		return strings.TrimSpace(scope.CacheNamespace)
	}
	return scope.ProviderID + "|" + scope.Model + "|" + policy.Mode.WireValue()
}

func evaluateColdBaseline(
	curEntries []modelcall.PromptSourceEntry,
	policy providerprofile.PromptCachePolicy,
	isRefresh bool,
	usage modelcall.TokenUsage,
) ([]observability.PromptCacheSemanticChange, []observability.PromptCachePhysicalWrite, int) {
	var coldChanges []observability.PromptCacheSemanticChange
	coldUnattributed := 0
	seen := make(map[string]struct{}, len(curEntries))
	for _, entry := range curEntries {
		if _, dup := seen[entry.SourceID]; dup {
			coldUnattributed++
			coldChanges = append(coldChanges, observability.PromptCacheSemanticChange{
				Tier:          string(entry.Tier),
				SourceID:      entry.SourceID,
				RowKind:       entry.RowKind,
				OrdFrom:       entry.OrdFrom,
				OrdThrough:    entry.OrdThrough,
				Cause:         observability.BreakCauseHostEdit,
				ReceiptReason: "duplicate_source_id",
				Unattributed:  true,
			})
			continue
		}
		seen[entry.SourceID] = struct{}{}
	}
	cause := observability.BreakCauseInitialWrite
	if isRefresh {
		cause = observability.BreakCauseRefreshMiss
	}
	return coldChanges, expandTTLBins(usage, policy, observability.PromptCachePhysicalWrite{
		Cause:            cause,
		AttributionBasis: attributionBasisProviderTotal,
	}), coldUnattributed
}

func detectSurvivorReorders(
	prevOrder, curOrder []string,
	curByID map[string]modelcall.PromptSourceEntry,
	receipts []modelcall.PromptChangeReceipt,
	changedIDs map[string]bool,
) ([]observability.PromptCacheSemanticChange, int) {
	var changes []observability.PromptCacheSemanticChange
	unattributed := 0
	prevRank := make(map[string]int, len(prevOrder))
	rank := 0
	for _, id := range prevOrder {
		if entry, ok := curByID[id]; ok && entry.Tier != modelcall.PromptSourceTierTail {
			prevRank[id] = rank
			rank++
		}
	}
	maxRankSeen := -1
	for _, id := range curOrder {
		r, surviving := prevRank[id]
		if !surviving {
			continue
		}
		if r < maxRankSeen {
			entry := curByID[id]
			if receipt, ok := findReorderReceipt(entry, receipts); !ok {
				unattributed++
				changes = append(changes, observability.PromptCacheSemanticChange{
					Tier:          string(entry.Tier),
					SourceID:      entry.SourceID,
					RowKind:       entry.RowKind,
					OrdFrom:       entry.OrdFrom,
					OrdThrough:    entry.OrdThrough,
					Cause:         observability.BreakCauseHostEdit,
					ReceiptReason: "reordered_survivor",
					Unattributed:  true,
				})
			} else if !changedIDs[id] {
				changes = append(changes, observability.PromptCacheSemanticChange{
					Tier:          string(entry.Tier),
					SourceID:      entry.SourceID,
					RowKind:       entry.RowKind,
					OrdFrom:       entry.OrdFrom,
					OrdThrough:    entry.OrdThrough,
					Cause:         observability.BreakCauseAuthorizedChange,
					ReceiptKind:   string(receipt.Kind),
					ReceiptReason: receipt.Reason,
				})
			}
			changedIDs[id] = true
			continue
		}
		maxRankSeen = r
	}
	return changes, unattributed
}

func detectMergedBlockDrift(
	prev breakBaseline,
	wireBlocks []modelcall.WireBlockProvenance,
	changedIDs map[string]bool,
) ([]observability.PromptCacheSemanticChange, int) {
	var changes []observability.PromptCacheSemanticChange
	unattributed := 0
	for _, wb := range wireBlocks {
		if len(wb.Sources) <= 1 || wb.ContentDigest == ([sha256.Size]byte{}) {
			continue
		}
		drifted := false
		if wb.ExpectedMergedDigest != ([sha256.Size]byte{}) {
			drifted = wb.ContentDigest != wb.ExpectedMergedDigest
		} else if prevDig, existed := prev.mergedBlocks[mergedBlockKey(wb)]; existed && prevDig != wb.ContentDigest {
			anySourceChanged := false
			for _, sp := range wb.Sources {
				if changedIDs[sp.SourceID] {
					anySourceChanged = true
					break
				}
			}
			drifted = !anySourceChanged
		}
		if drifted {
			unattributed++
			changes = append(changes, observability.PromptCacheSemanticChange{
				Tier:          string(wb.Sources[0].Tier),
				SourceID:      "wire_merged:" + mergedBlockKey(wb),
				RowKind:       string(wb.Section),
				Cause:         observability.BreakCauseHostEdit,
				ReceiptReason: "adapter_merged_block_drift",
				Unattributed:  true,
			})
		}
	}
	return changes, unattributed
}
