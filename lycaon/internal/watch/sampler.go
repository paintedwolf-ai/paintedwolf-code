package watch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/readiness"
	"github.com/lycaon/lycaon/internal/watchkind"
)

const (
	MaxConcurrentProbes   = 4
	MaxSamplerSubscribers = 256
	SamplerMinInterval    = 250 * time.Millisecond
	SamplerMaxInterval    = 2 * time.Second
)

// ProbeKey isolates sampled probes by authority domain, kind, and normalized target.
type ProbeKey struct {
	AuthorityDomain string
	Kind            string
	Target          string
}

type probeOutcome struct {
	Known     bool
	Satisfied bool
	Status    int
	// Barrier says why the session may not reach the endpoint, if it may not.
	Barrier string
}

type probeSubscriber struct {
	watchID string
	altIdx  int
}

type probeGroup struct {
	id          string
	key         ProbeKey
	condition   awaitstore.Condition
	authority   Authority
	owner       Owner
	toolCallID  string
	interval    time.Duration
	subscribers map[string]probeSubscriber
	probeCount  int64
}

// Sampler schedules bounded, fair, deduplicated readiness probes on the shared deadline heap.
type Sampler struct {
	mu         sync.Mutex
	groupsByID map[string]*probeGroup
	watchToIDs map[string][]string
	totalRuns  int64
}

func newSampler() *Sampler {
	return &Sampler{
		groupsByID: make(map[string]*probeGroup),
		watchToIDs: make(map[string][]string),
	}
}

func buildAuthorityDomain(owner Owner, auth Authority) string {
	ports := append([]uint16(nil), auth.LoopbackPorts...)
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	var portStrs []string
	for _, p := range ports {
		portStrs = append(portStrs, strconv.Itoa(int(p)))
	}
	rootSess := strings.TrimSpace(auth.RootSessionID)
	if rootSess == "" {
		rootSess = strings.TrimSpace(owner.SessionID)
	}
	return fmt.Sprintf("job=%s|proj=%s|root=%s|ws=%s|lb=%t|ports=%s", owner.WorkerJobID,
		strings.TrimSpace(owner.ProjectID),
		rootSess,
		strings.TrimSpace(auth.WorkspaceID),
		auth.LoopbackGranted || len(ports) > 0,
		strings.Join(portStrs, ","),
	)
}

func buildProbeKey(owner Owner, auth Authority, cond awaitstore.Condition) (ProbeKey, bool) {
	domain := buildAuthorityDomain(owner, auth)
	switch cond.Kind {
	case "http_ready":
		method := strings.ToUpper(strings.TrimSpace(cond.Method))
		if method == "" {
			method = "GET"
		}
		sMin, sMax := cond.StatusMin, cond.StatusMax
		if sMin == 0 {
			sMin = 200
		}
		if sMax == 0 {
			sMax = 399
		}
		target := fmt.Sprintf("%s|%s|%d..%d", method, strings.TrimSpace(cond.URL), sMin, sMax)
		return ProbeKey{AuthorityDomain: domain, Kind: "http_ready", Target: target}, true
	case "port_ready":
		host := strings.ToLower(strings.TrimSpace(cond.Host))
		if host == "" {
			host = "localhost"
		}
		target := fmt.Sprintf("%s:%d", host, cond.Port)
		return ProbeKey{AuthorityDomain: domain, Kind: "port_ready", Target: target}, true
	case "file_change":
		grant, ok := boundWatchRoot(auth, cond.Root)
		if !ok || grant.Path == "" {
			return ProbeKey{}, false
		}
		fDomain := fmt.Sprintf("%s|branch=%s|rootpath=%s", domain, grant.BranchID, filepath.Clean(grant.Path))
		target := fmt.Sprintf("%s|%s|%s", cond.Root, cond.Path, cond.Glob)
		return ProbeKey{AuthorityDomain: fDomain, Kind: "file_change", Target: target}, true
	case "git_ref":
		grant, ok := boundWatchRoot(auth, cond.Root)
		if !ok || grant.Path == "" {
			return ProbeKey{}, false
		}
		gDomain := fmt.Sprintf("%s|branch=%s|rootpath=%s", domain, grant.BranchID, filepath.Clean(grant.Path))
		target := fmt.Sprintf("%s|%s", cond.Root, cond.Ref)
		return ProbeKey{AuthorityDomain: gDomain, Kind: "git_ref", Target: target}, true
	default:
		return ProbeKey{}, false
	}
}

func probeGroupID(key ProbeKey) string {
	sum := sha256.Sum256([]byte(key.AuthorityDomain + "\x00" + key.Kind + "\x00" + key.Target))
	return "probe:" + hex.EncodeToString(sum[:12])
}

func subscribeWatchSampler(s *Store, reg Registration, now time.Time) {
	if s == nil || s.sampler == nil || !reg.Lifecycle.State.IsWatching() || reg.isProposal() {
		return
	}
	s.sampler.unsubscribeWatch(reg.WatchID, s.heap)

	var scheduledIDs []string
	var dueTimes []time.Time

	s.sampler.mu.Lock()
	for i, cond := range reg.Conditions {
		key, ok := buildProbeKey(reg.Owner, reg.Authority, cond)
		if !ok {
			continue
		}
		gid := probeGroupID(key)
		grp, exists := s.sampler.groupsByID[gid]
		if !exists {
			grp = &probeGroup{
				id:          gid,
				key:         key,
				condition:   cond,
				authority:   reg.Authority,
				owner:       reg.Owner,
				toolCallID:  reg.InvocationID,
				interval:    SamplerMinInterval,
				subscribers: make(map[string]probeSubscriber),
			}
			s.sampler.groupsByID[gid] = grp
		} else {
			grp.interval = SamplerMinInterval
		}
		subID := fmt.Sprintf("%s:%d", reg.WatchID, i)
		grp.subscribers[subID] = probeSubscriber{watchID: reg.WatchID, altIdx: i}
		s.sampler.watchToIDs[reg.WatchID] = append(s.sampler.watchToIDs[reg.WatchID], gid)
		scheduledIDs = append(scheduledIDs, gid)
		dueTimes = append(dueTimes, now.Add(SamplerMinInterval))
	}
	s.sampler.mu.Unlock()

	for idx, gid := range scheduledIDs {
		s.heap.Upsert(KindSamplerProbe, gid, dueTimes[idx])
	}
}

func (sm *Sampler) unsubscribeWatch(watchID string, heap *DeadlineHeap) {
	if sm == nil || watchID == "" {
		return
	}
	var emptyIDs []string
	sm.mu.Lock()
	gids := sm.watchToIDs[watchID]
	delete(sm.watchToIDs, watchID)
	for _, gid := range gids {
		grp, ok := sm.groupsByID[gid]
		if !ok {
			continue
		}
		for subID, sub := range grp.subscribers {
			if sub.watchID == watchID {
				delete(grp.subscribers, subID)
			}
		}
		if len(grp.subscribers) == 0 {
			delete(sm.groupsByID, gid)
			emptyIDs = append(emptyIDs, gid)
		}
	}
	sm.mu.Unlock()

	for _, gid := range emptyIDs {
		heap.Remove(KindSamplerProbe, gid)
	}
}

func (sm *Sampler) rebindJobOwner(watchID, fromJobID, toJobID string) {
	if sm == nil || watchID == "" || toJobID == "" {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	for _, gid := range sm.watchToIDs[watchID] {
		if grp, ok := sm.groupsByID[gid]; ok && grp.owner.WorkerJobID == fromJobID {
			grp.owner.WorkerJobID = toJobID
			grp.owner = grp.owner.Normalized()
		}
	}
}

// Reinsert deferred groups first. At equal deadlines heap sequence gives
// them the next round before any group served in this pass.
func stepSamplerRoundRobin(s *Store, ctx context.Context, now time.Time, due []DeadlineEntry) error {
	var selected []*probeGroup
	var entries []DeadlineEntry
	s.sampler.mu.Lock()
	for _, entry := range due {
		grp := s.sampler.groupsByID[entry.Key.ID]
		if grp == nil || len(grp.subscribers) == 0 {
			continue
		}
		if len(selected) >= MaxConcurrentProbes {
			entry.DueAt = now.Add(SamplerMinInterval)
			s.heap.scheduleIfAbsent(entry)
			continue
		}
		cp := *grp
		cp.subscribers = maps.Clone(grp.subscribers)
		selected = append(selected, &cp)
		entries = append(entries, entry)
	}
	s.sampler.mu.Unlock()
	if len(selected) == 0 {
		return nil
	}

	var failures []error
	eligible := selected[:0]
	eligibleEntries := entries[:0]
	for i, grp := range selected {
		if err := filterProbeSubscribers(ctx, s, grp); err != nil {
			failures = append(failures, s.retryDeadline(ctx, entries[i], err))
			continue
		}
		if len(grp.subscribers) > 0 {
			eligible = append(eligible, grp)
			eligibleEntries = append(eligibleEntries, entries[i])
		}
	}
	selected = eligible
	type resultItem struct {
		grp *probeGroup
		out probeOutcome
	}
	results := make([]resultItem, len(selected))
	var wg sync.WaitGroup
	for idx, grp := range selected {
		wg.Add(1)
		go func(i int, g *probeGroup) {
			defer wg.Done()
			results[i] = resultItem{grp: g, out: executeReadinessProbe(ctx, g)}
		}(idx, grp)
	}
	wg.Wait()

	for i, item := range results {
		if err := applyProbeGroupResult(s, ctx, item.grp, item.out, now); err != nil {
			failures = append(failures, s.retryDeadline(ctx, eligibleEntries[i], err))
		}
	}
	return errors.Join(failures...)
}

func applyProbeGroupResult(s *Store, ctx context.Context, snapshot *probeGroup, out probeOutcome, now time.Time) error {
	s.sampler.mu.Lock()
	liveGrp, stillExists := s.sampler.groupsByID[snapshot.id]
	if stillExists {
		liveGrp.probeCount++
		s.sampler.totalRuns++
	}
	s.sampler.mu.Unlock()

	subs := make([]probeSubscriber, 0, len(snapshot.subscribers))
	for _, sub := range snapshot.subscribers {
		subs = append(subs, sub)
	}
	sort.Slice(subs, func(i, j int) bool {
		if subs[i].watchID != subs[j].watchID {
			return subs[i].watchID < subs[j].watchID
		}
		return subs[i].altIdx < subs[j].altIdx
	})

	stateChanged := false
	var failures []error
	seenWatch := map[string]bool{}
	for _, sub := range subs {
		var changed bool
		var err error
		if watchkind.Is(snapshot.condition.Kind, watchkind.IsSourceBacked) {
			if seenWatch[sub.watchID] {
				continue
			}
			seenWatch[sub.watchID] = true
			changed, err = reconcileSourceWatchByID(s, ctx, sub.watchID)
		} else {
			changed, err = applySubscriberProbeOutcome(s, ctx, sub, snapshot.condition, out)
		}
		if err != nil {
			failures = append(failures, err)
		}
		stateChanged = stateChanged || changed
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}

	var nextDue time.Time
	s.sampler.mu.Lock()
	if grp, ok := s.sampler.groupsByID[snapshot.id]; ok && len(grp.subscribers) > 0 {
		if stateChanged {
			grp.interval = SamplerMinInterval
		} else if grp.interval < SamplerMaxInterval {
			grp.interval *= 2
			if grp.interval > SamplerMaxInterval {
				grp.interval = SamplerMaxInterval
			}
		}
		nextDue = now.Add(grp.interval)
	}
	s.sampler.mu.Unlock()

	if !nextDue.IsZero() {
		s.heap.Upsert(KindSamplerProbe, snapshot.id, nextDue)
	}
	return nil
}

func readinessCursorKeys(altIdx int) (armedKey, epKey string) {
	return fmt.Sprintf("ready:armed:%d", altIdx), fmt.Sprintf("ready:ep:%d", altIdx)
}

func applySubscriberProbeOutcome(s *Store, ctx context.Context, sub probeSubscriber, cond awaitstore.Condition, out probeOutcome) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, sub.watchID)
	_ = tx.Rollback()
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if reg.Lifecycle.State != StateLive {
		s.sampler.unsubscribeWatch(reg.WatchID, s.heap)
		return false, nil
	}

	if allowed, _, err := checkWatchAuthority(s, ctx, reg, cond.Kind); err != nil {
		return false, err
	} else if !allowed {
		return true, s.MarkSourceLost(ctx, reg.WatchID)
	}
	if out.Barrier != "" {
		ev := endpointEvidence(cond)
		ev["reason"] = out.Barrier
		_, _, err := s.RecordMatch(ctx, reg.WatchID, MatchInput{
			SourceKind: cond.Kind, OccurrenceID: fmt.Sprintf("%s:%d:%s", cond.Kind, sub.altIdx, out.Barrier),
			Outcome: awaitstore.OutcomeDenied, Evidence: ev, SourceLost: true,
		}, nil)
		return true, err
	}
	// Unknown or inaccessible probe state neither proves readiness nor re-arms a level predicate.
	if !out.Known {
		return false, nil
	}

	armedKey, epKey := readinessCursorKeys(sub.altIdx)
	armed := reg.Cursors[armedKey] != "false"

	if !out.Satisfied {
		if !armed {
			return true, updateWatchCursor(s, ctx, reg.WatchID, armedKey, "true")
		}
		return false, nil
	}
	if !armed {
		return false, nil
	}

	ep, _ := strconv.Atoi(reg.Cursors[epKey])
	ep++
	occID := fmt.Sprintf("%s:%d:ep%d", cond.Kind, sub.altIdx, ep)
	ev := endpointEvidence(cond)
	if cond.Kind == "http_ready" {
		ev["status"] = out.Status
	}
	_, _, err = s.RecordMatch(ctx, reg.WatchID, MatchInput{
		SourceKind:   cond.Kind,
		OccurrenceID: occID,
		Outcome:      awaitstore.OutcomeSatisfied,
		Evidence:     ev,
	}, map[string]string{
		armedKey: "false",
		epKey:    strconv.Itoa(ep),
	})
	return true, err
}

func endpointEvidence(cond awaitstore.Condition) map[string]any {
	ev := map[string]any{"kind": cond.Kind}
	if cond.Kind == "http_ready" {
		ev["url"], ev["method"] = cond.URL, cond.Method
	} else {
		ev["host"], ev["port"] = cond.Host, cond.Port
	}
	return ev
}

func updateWatchCursor(s *Store, ctx context.Context, watchID, key, val string) error {
	nowStr := s.clock.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx,
		updateWatchCursorSQL,
		"$."+key, val, nowStr, watchID)
	return err
}

func executeReadinessProbe(ctx context.Context, grp *probeGroup) probeOutcome {
	switch grp.condition.Kind {
	case "http_ready":
		return probeHTTPReady(ctx, grp)
	case "port_ready":
		return probePortReady(ctx, grp)
	default:
		return probeOutcome{}
	}
}

func probeHTTPReady(ctx context.Context, grp *probeGroup) probeOutcome {
	cond := grp.condition
	method := strings.ToUpper(strings.TrimSpace(cond.Method))
	if method == "" {
		method = "GET"
	}
	sMin, sMax := cond.StatusMin, cond.StatusMax
	if sMin == 0 {
		sMin = 200
	}
	if sMax == 0 {
		sMax = 399
	}
	access := samplerAccess(grp)
	defer confine.ForgetEgressAction(access.Command.SessionID, access.Command.ToolCallID)
	result := readiness.HTTP(ctx, access, method, cond.URL)
	return sampledOutcome(result, result.Status >= sMin && result.Status <= sMax)
}

func probePortReady(ctx context.Context, grp *probeGroup) probeOutcome {
	host := strings.TrimSpace(grp.condition.Host)
	if host == "" {
		host = "localhost"
	}
	return sampledOutcome(readiness.TCP(ctx, samplerAccess(grp), host, grp.condition.Port), true)
}

// sampledOutcome reads a check for a condition that an answer satisfies when
// accepted.
func sampledOutcome(result readiness.Result, accepted bool) probeOutcome {
	switch result.Verdict {
	case readiness.Answered:
		return probeOutcome{Known: true, Satisfied: accepted, Status: result.Status}
	case readiness.Silent:
		return probeOutcome{Known: true}
	case readiness.OutOfReach:
		return probeOutcome{Barrier: "out_of_reach"}
	case readiness.HostDenied:
		return probeOutcome{Barrier: "host_denied"}
	case readiness.Unknown:
	}
	return probeOutcome{}
}

func samplerAccess(grp *probeGroup) readiness.Access {
	root := strings.TrimSpace(grp.authority.RootSessionID)
	if root == "" {
		root = grp.owner.SessionID
	}
	call := strings.TrimSpace(grp.toolCallID)
	if call == "" {
		call = grp.id
	}
	return readiness.Access{
		Command: confine.EgressCommand{
			SessionID: grp.owner.SessionID, RootSessionID: root, ProjectID: grp.owner.ProjectID,
			ProjectDir: grp.authority.ProjectDir, ToolCallID: call, Image: "watch",
		},
		Loopback: func(port uint16) bool { return samplerPortCovered(grp.authority, port) },
	}
}

func samplerPortCovered(auth Authority, port uint16) bool {
	if len(auth.LoopbackPorts) > 0 {
		for _, allowed := range auth.LoopbackPorts {
			if allowed == port {
				return true
			}
		}
		return false
	}
	return auth.LoopbackGranted
}

//go:embed update_watch_cursor.sql
var updateWatchCursorSQL string
