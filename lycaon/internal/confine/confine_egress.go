package confine

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/githelper"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// EgressCommand attributes a broker connection to its command.
type EgressCommand struct {
	// OwnedLoopbackPorts is conditional per-invocation admission, never a raw grant.
	OwnedLoopbackPorts []uint16
	SessionID          string
	RootSessionID      string // coordinator chat id when SessionID is a worker; empty ⇒ SessionID is the chat
	ProjectID          string
	ProjectDir         string
	ToolCallID         string
	// ActionID is the native child execution, separate from the actual model call.
	ActionID string
	// ToolName is the argv-running tool associated with this token (command, verify, …).
	ToolName    string
	Image       string // semantic tool image when there is no command line
	CommandLine string // exact command attributed to this execution
	// DeclaredHosts is the host-derived destination set for this action.
	DeclaredHosts []string
	// Origin is how a retrieval tool came by the requested address. It holds
	// for every redirect hop of that request.
	Origin AddressOrigin
	// NamedHosts are hosts the agent wrote into a request whose other
	// destinations are the tool's sources, such as a search's site operator.
	NamedHosts []string
	// ReducedPackageExecution restricts egress to reviewed registries.
	ReducedPackageExecution bool
	// UserRule is the matching ask-rule citation.
	UserRule *EgressUserRule
}

// EffectActionID preserves retained model actions and separates native children.
func (c EgressCommand) EffectActionID() string {
	if c.ActionID != "" {
		return c.ActionID
	}
	return c.ToolCallID
}

// EgressUserRule is a redaction-safe rule citation.
type EgressUserRule struct {
	Category string
	Pattern  string
	Subject  string
	UnitID   string
	PackID   string
	Scope    string
}

// NormalizeDeclaredHosts returns a stable declared destination set.
func NormalizeDeclaredHosts(hosts []string) []string {
	if len(hosts) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(hosts))
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// DeclaresHost reports whether host is part of this action's declared destination set.
func (c EgressCommand) DeclaresHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" || len(c.DeclaredHosts) == 0 {
		return false
	}
	for _, h := range c.DeclaredHosts {
		if h == host {
			return true
		}
	}
	return false
}

// DeclaredHostsDigest identifies a declared destination set without exposing it.
func DeclaredHostsDigest(hosts []string) (string, int) {
	normalized := NormalizeDeclaredHosts(hosts)
	if len(normalized) == 0 {
		return "", 0
	}
	sum := sha256.Sum256([]byte(strings.Join(normalized, "\x00")))
	return base64.RawURLEncoding.EncodeToString(sum[:]), len(normalized)
}

// EgressHost is one destination a confined command reached (or was blocked from).
type EgressHost struct {
	Host           string
	Port           uint16 `json:",omitempty"`
	Transport      string `json:",omitempty"`
	RequestMethod  string `json:",omitempty"`
	RequestPath    string `json:",omitempty"`
	ResponseStatus int    `json:",omitempty"`
	Outcome        string `json:",omitempty"`
	Allowed        bool
	// Inherited marks a destination reached by a process an earlier command left
	// running. This action answered for it; it did not make the request.
	Inherited bool `json:",omitempty"`
	Attempts  int
	// Reply is the broker's number of the attempt that ResponseStatus, Outcome
	// and DialError describe, and zero before the first reply.
	Reply uint64 `json:"-"`
	// DialError is the latest upstream failure after policy allowed the dial.
	DialError string `json:",omitempty"`
	// Detection is the rule that held the connection for review, if one did.
	Detection *EgressDetectionCitation `json:"-"`
}

// EgressDetectionCitation identifies the rule that held a connection.
type EgressDetectionCitation struct {
	// Tagged distinguishes absent effect metadata from false values.
	External      bool
	Local         bool
	Unrecoverable bool
	Tagged        bool
	PackID        string
	RuleID        string
	RuleTitle     string
	Level         string
	CorrelationID string
}

// EgressDetectionObservation is the broker-normalized connection attempt passed
// to an optional detection overlay before dialing.
type EgressDetectionObservation struct {
	Endpoint      egressproxy.Endpoint
	Image         string
	CommandLine   string
	SessionID     string
	ActionID      string
	Origin        string
	DecisionStage string
}

// EgressDetectionSource runs after host rules and before automatic allows.
type EgressDetectionSource interface {
	Match(observation EgressDetectionObservation) (EgressDetectionCitation, bool)
	// Escalates uses the approval posture.
	Escalates(match EgressDetectionCitation, approvalPosture gate.Posture) bool
}

// EgressResolver returns the approval decision for one observed destination.
type EgressResolver func(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint, detection *EgressDetectionCitation) bool

// EgressPosture is the default when no host rule matches.
type EgressPosture int

const (
	// PostureObserve records and allows unmatched hosts.
	PostureObserve EgressPosture = iota
	// PostureAsk raises the approval card the first time a command reaches a new host.
	PostureAsk
)

var (
	postureMu   sync.RWMutex
	currentPstr = PostureObserve
)

// SetEgressPosture sets the default network posture.
func SetEgressPosture(p EgressPosture) {
	postureMu.Lock()
	currentPstr = p
	postureMu.Unlock()
}

func currentPosture() EgressPosture {
	postureMu.RLock()
	defer postureMu.RUnlock()
	return currentPstr
}

// PostureString is the wire token for a posture.
func PostureString(p EgressPosture) string {
	if p == PostureAsk {
		return "ask"
	}
	return "observe"
}

// egressBrokerT coordinates per-action network decisions.
type egressBrokerT struct {
	mu            sync.Mutex
	verdict       scopedstore.LRU[bool]    // exact action + approval subject key → allow
	waiters       map[string][]chan bool   // keys currently parked on the resolver
	tokens        map[string]EgressCommand // action lineage → identity
	egress        map[string][]EgressHost  // action lineage → bounded endpoint decisions
	egressOmitted map[string]int           // action lineage → connections that egress does not name
	attempts      uint64                   // numbers every attempt of every action in one order
	loopback      map[string]func(uint16) bool
	// waits hear when an action's dial waits on a person.
	waits         map[string]personwait.Observer
	ownedLoopback *ownedLoopbackRegistration
	// lineages retains an action's identity past its lease so a process it left
	// running can still be placed against its project.
	lineages      map[string]EgressCommand
	lineageSeq    map[string]uint64
	lineageAge    []string
	lineageOrder  uint64
	resolver      EgressResolver
	resolverOwner *egressResolverRegistration
}

// retainedLineages bounds how many ended actions stay placeable.
const retainedLineages = 256

var egressBroker = &egressBrokerT{
	waiters:       map[string][]chan bool{},
	tokens:        map[string]EgressCommand{},
	egress:        map[string][]EgressHost{},
	egressOmitted: map[string]int{},
	loopback:      map[string]func(uint16) bool{},
	waits:         map[string]personwait.Observer{},
	lineages:      map[string]EgressCommand{},
	lineageSeq:    map[string]uint64{},
}

var (
	approvalsDisabledMu  sync.RWMutex
	approvalsDisabledSrc func(EgressCommand) bool
)

// SetApprovalsDisabledSource sets the live discretionary-prompt switch.
func SetApprovalsDisabledSource(fn func(EgressCommand) bool) {
	approvalsDisabledMu.Lock()
	approvalsDisabledSrc = fn
	approvalsDisabledMu.Unlock()
}

func approvalsDisabled(cmd EgressCommand) bool {
	approvalsDisabledMu.RLock()
	fn := approvalsDisabledSrc
	approvalsDisabledMu.RUnlock()
	return fn != nil && fn(cmd)
}

var (
	egressPostureResolverMu sync.RWMutex
	egressPostureResolver   func(EgressCommand) EgressPosture
)

// SetEgressPostureResolver installs the per-action posture reader.
func SetEgressPostureResolver(fn func(EgressCommand) EgressPosture) {
	egressPostureResolverMu.Lock()
	egressPostureResolver = fn
	egressPostureResolverMu.Unlock()
}

// EffectivePosture resolves the per-action network posture.
func EffectivePosture(cmd EgressCommand) EgressPosture {
	egressPostureResolverMu.RLock()
	fn := egressPostureResolver
	egressPostureResolverMu.RUnlock()
	if fn != nil {
		return fn(cmd)
	}
	return currentPosture()
}

var (
	egressDetectionMu      sync.RWMutex
	egressDetectionSrc     EgressDetectionSource
	detectionPermPostureFn func(EgressCommand) gate.Posture
)

// SetEgressDetectionSource installs the detection-pack CONNECT overlay. Nil disables it.
func SetEgressDetectionSource(src EgressDetectionSource) {
	egressDetectionMu.Lock()
	egressDetectionSrc = src
	egressDetectionMu.Unlock()
}

// SetDetectionApprovalPosture installs the detection severity posture reader.
func SetDetectionApprovalPosture(fn func(EgressCommand) gate.Posture) {
	egressDetectionMu.Lock()
	detectionPermPostureFn = fn
	egressDetectionMu.Unlock()
}

func currentEgressDetection(cmd EgressCommand) (EgressDetectionSource, gate.Posture) {
	egressDetectionMu.RLock()
	defer egressDetectionMu.RUnlock()
	var posture gate.Posture
	if detectionPermPostureFn != nil {
		posture = detectionPermPostureFn(cmd)
	}
	return egressDetectionSrc, posture
}

// Egress decision origins matching what in-run transports pass to ruleOrPosture.
const (
	EgressOriginAttributedHost = "attributed_host"
	EgressOriginConfinedProxy  = "confined_proxy"
)

// EgressPreDialDecision is the outcome of ruleOrPosture before any human ask.
type EgressPreDialDecision struct {
	Allowed   bool
	Decided   bool
	Reason    string
	Rule      *EgressUserRule
	Detection *EgressDetectionCitation
}

// DecidePreRunEgress runs the exact same ruleOrPosture decision that in-run
// hops run, with the origin that transport uses in-run.
func DecidePreRunEgress(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint, origin string) EgressPreDialDecision {
	allow, decided, reason, rule, det := egressBroker.ruleOrPosture(ctx, cmd, ep, origin)
	return EgressPreDialDecision{
		Allowed:   allow,
		Decided:   decided,
		Reason:    reason,
		Rule:      rule,
		Detection: det,
	}
}

// RecordApprovedEgressAction records an approved pre-run egress decision in the
// action's verdict cache under every transport egressproxy admits, so in-run
// dials for that (host, port) raise no card regardless of transport.
func RecordApprovedEgressAction(cmd EgressCommand, ep egressproxy.Endpoint, detection *EgressDetectionCitation) {
	for _, transport := range egressproxy.AllTransports() {
		tEP := ep
		tEP.Transport = transport
		if key := egressVerdictKey(cmd, cmd.EffectActionID(), tEP, detection); key != "" {
			egressBroker.verdict.Store(key, true)
		}
	}
}

// loopbackConnectAuthority projects the boundary's local port grant.
func loopbackConnectAuthority(c *Confinement) func(uint16) bool {
	if c == nil || !c.LoopbackConnect {
		return nil
	}
	ports := append([]uint16(nil), c.LoopbackConnectPorts...)
	return func(port uint16) bool {
		// An unnarrowed grant is every local port, as writeLoopbackConnectRules emits.
		if len(ports) == 0 {
			return true
		}
		for _, granted := range ports {
			if granted == port {
				return true
			}
		}
		return false
	}
}

// ForgetEgressAction expires every verdict for one completed action.
// Other actions' verdicts are retained.
func ForgetEgressAction(sessionID, actionID string) {
	egressBroker.mu.Lock()
	egressBroker.forgetActionLocked(sessionID, actionID)
	egressBroker.mu.Unlock()
}

func (b *egressBrokerT) forgetActionLocked(sessionID, actionID string) {
	sessionID = strings.TrimSpace(sessionID)
	actionID = strings.TrimSpace(actionID)
	if sessionID == "" || actionID == "" {
		return
	}
	b.forgetVerdictsLocked(sessionID + "\x00" + actionID + "\x00")
}

// ForgetEgressSession releases completed decisions for a session.
func ForgetEgressSession(sessionID string) {
	egressBroker.mu.Lock()
	egressBroker.forgetSessionLocked(sessionID)
	egressBroker.mu.Unlock()
}

func (b *egressBrokerT) forgetSessionLocked(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	b.forgetVerdictsLocked(sessionID + "\x00")
}

// verdictKeyKinds are the shapes egressVerdictKey writes; each continues with
// the session and action that own the verdict.
var verdictKeyKinds = [...]string{"endpoint", "declared", "detection"}

// forgetVerdictsLocked drops every verdict of every shape whose
// session-and-action scope starts with scope.
func (b *egressBrokerT) forgetVerdictsLocked(scope string) {
	for key := range b.verdict.Snapshot() {
		for _, kind := range verdictKeyKinds {
			if strings.HasPrefix(key, kind+"\x00"+scope) {
				b.verdict.Delete(key)
				break
			}
		}
	}
}

// observeEndpoint counts an attempt and returns its number.
func (b *egressBrokerT) observeEndpoint(token string, ep egressproxy.Endpoint, allowed bool, detection *EgressDetectionCitation) uint64 {
	host := ep.Host
	if token == "" || host == "" {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	command, attributed := b.tokens[token]
	if !attributed {
		return 0
	}
	b.attempts++
	attempt := b.attempts
	if h := b.observedLocked(token, ep, allowed); h != nil {
		h.Attempts++
		if detection != nil {
			h.Detection = detection
		}
		return attempt
	}
	obs := EgressHost{
		Host:          host,
		Port:          ep.Port,
		Transport:     string(ep.Transport),
		RequestMethod: ep.RequestMethod,
		RequestPath:   ep.RequestPath,
		Allowed:       allowed,
		Inherited:     ep.Inherited,
		Attempts:      1,
		Detection:     detection,
	}
	if len(b.egress[token]) >= maxEgressEndpointsPerCommand {
		if allowed {
			b.egressOmitted[token]++
			return attempt
		}
		packageDenied := command.ReducedPackageExecution && !command.DeclaresHost(host)
		for i, retained := range b.egress[token] {
			// Preserve the strongest observed refusal.
			if retained.Allowed || (packageDenied && command.DeclaresHost(retained.Host)) {
				b.egressOmitted[token] += retained.Attempts
				b.egress[token][i] = obs
				return attempt
			}
		}
		b.egressOmitted[token]++
		return attempt
	}
	b.egress[token] = append(b.egress[token], obs)
	return attempt
}

func sameEgressEndpoint(observed EgressHost, ep egressproxy.Endpoint) bool {
	return observed.Host == ep.Host && observed.Port == ep.Port && observed.Transport == string(ep.Transport) &&
		observed.RequestMethod == ep.RequestMethod && observed.RequestPath == ep.RequestPath &&
		observed.Inherited == ep.Inherited
}

// Denial evidence takes precedence when endpoint detail reaches this bound.
const maxEgressEndpointsPerCommand = 64

func (b *egressBrokerT) observedLocked(token string, ep egressproxy.Endpoint, allowed bool) *EgressHost {
	for i := range b.egress[token] {
		if h := &b.egress[token][i]; h.Allowed == allowed && sameEgressEndpoint(*h, ep) {
			return h
		}
	}
	return nil
}

// repliedLocked returns the observation that takes the reply to ep's attempt,
// cleared of an earlier attempt's reply, or nil when it shows a later one's.
func (b *egressBrokerT) repliedLocked(token string, ep egressproxy.Endpoint, allowed bool) *EgressHost {
	h := b.observedLocked(token, ep, allowed)
	if h == nil || ep.Attempt < h.Reply {
		return nil
	}
	if ep.Attempt > h.Reply {
		h.Reply, h.ResponseStatus, h.Outcome, h.DialError = ep.Attempt, 0, "", ""
	}
	return h
}

// reportDialOutcome records the upstream connection result.
func (b *egressBrokerT) reportDialOutcome(token string, ep egressproxy.Endpoint, dialErr error) {
	if token == "" || ep.Host == "" {
		return
	}
	var connectedCmd EgressCommand
	connected := false
	b.mu.Lock()
	cmd, attributed := b.tokens[token]
	if !attributed {
		b.mu.Unlock()
		return
	}
	if h := b.repliedLocked(token, ep, true); h != nil {
		if dialErr == nil {
			h.DialError = ""
			h.Outcome = "connected"
		} else {
			h.DialError = dialErrorLabel(dialErr)
			h.Outcome = "connect_failed"
		}
	}
	if dialErr == nil && b.observedLocked(token, ep, true) != nil {
		connectedCmd = cmd
		connected = true
	}
	b.mu.Unlock()
	if connected {
		observeBrokerConnectionWEA(connectedCmd, ep)
	}
}

func (b *egressBrokerT) reportHTTPOutcome(token string, ep egressproxy.Endpoint, statusCode int, requestErr error) {
	if token == "" || ep.Host == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, attributed := b.tokens[token]; !attributed {
		return
	}
	if h := b.repliedLocked(token, ep, true); h != nil {
		h.ResponseStatus = statusCode
		if requestErr == nil {
			h.Outcome = "response_received"
		} else {
			h.Outcome = "request_failed"
		}
	}
}

// dialErrorLabel names a dial failure from its typed error; an unrecognized
// error keeps its message, truncated.
func dialErrorLabel(err error) string {
	if err == nil {
		return ""
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return "connection refused"
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return "no route to host"
	}
	if errors.Is(err, syscall.ETIMEDOUT) {
		return "timeout"
	}
	if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return "permission denied"
	}
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120]
	}
	return msg
}

func (b *egressBrokerT) decideEndpoint(ctx context.Context, token string, ep egressproxy.Endpoint) bool {
	return b.decideEndpointDecision(ctx, token, ep).Allowed
}

func (b *egressBrokerT) decideEndpointDecision(ctx context.Context, token string, ep egressproxy.Endpoint) egressproxy.EndpointDecision {
	decision, detection := b.decideVerdictEndpoint(ctx, token, ep)
	decision.Attempt = b.observeEndpoint(token, ep, decision.Allowed, detection)
	b.mu.Lock()
	cmd, attributed := b.tokens[token]
	b.mu.Unlock()
	if attributed {
		observeBrokerDecisionWEA(cmd, ep, decision.Allowed)
	}
	return decision
}

// DecideAttributedHTTPRequest gates an attributed request with pack metadata.
func DecideAttributedHTTPRequest(ctx context.Context, cmd EgressCommand, host, method, path string) bool {
	host = strings.TrimSpace(host)
	if host == "" || strings.TrimSpace(cmd.SessionID) == "" {
		return true
	}
	ep, err := egressproxy.ParseHTTPEndpoint(host, egressproxy.TransportHTTPRequest)
	if err != nil {
		return false
	}
	ep.RequestMethod = strings.ToUpper(strings.TrimSpace(method))
	ep.RequestPath = strings.TrimSpace(path)
	return egressBroker.decideAttributedEndpoint(ctx, cmd, ep)
}

// DecideAttributedEndpoint gates one transport endpoint for an action. A
// confined launch of the same action dialing that endpoint reuses the verdict.
func DecideAttributedEndpoint(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint) bool {
	if strings.TrimSpace(ep.Host) == "" || strings.TrimSpace(cmd.SessionID) == "" {
		return true
	}
	return egressBroker.decideAttributedEndpoint(ctx, cmd, ep)
}

func (b *egressBrokerT) decideAttributedEndpoint(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint) bool {
	allow, decided, _, rule, det := b.ruleOrPosture(ctx, cmd, ep, EgressOriginAttributedHost)
	if decided {
		return allow
	}
	cmd.UserRule = rule
	return b.askOrCache(ctx, cmd, true, cmd.EffectActionID(), ep, det)
}

func (b *egressBrokerT) decideVerdictEndpoint(ctx context.Context, token string, ep egressproxy.Endpoint) (egressproxy.EndpointDecision, *EgressDetectionCitation) {
	b.mu.Lock()
	cmd, attributed := b.tokens[token]
	waits := b.waits[token]
	b.mu.Unlock()
	if waits != nil {
		ctx = personwait.WithObserver(ctx, waits)
	}
	allow, decided, reason, rule, det := b.ruleOrPosture(ctx, cmd, ep, EgressOriginConfinedProxy)
	if decided {
		return egressproxy.EndpointDecision{Allowed: allow, Reason: reason}, det
	}
	cmd.UserRule = rule
	if attributed {
		if allow, taken := b.actionVerdict(cmd, ep, det); taken {
			if allow {
				return egressproxy.EndpointDecision{Allowed: true}, det
			}
			return egressproxy.EndpointDecision{Allowed: false, Reason: policycode.ApprovalDenied.String()}, det
		}
	}
	if b.askOrCache(ctx, cmd, attributed, token, ep, det) {
		return egressproxy.EndpointDecision{Allowed: true}, det
	}
	if !attributed {
		return egressproxy.EndpointDecision{Allowed: false, Reason: "unattributed_posture_deny"}, det
	}
	return egressproxy.EndpointDecision{Allowed: false, Reason: policycode.ApprovalDenied.String()}, det
}

// actionVerdict is a decision the host already took for this endpoint on the
// launching action's behalf, such as a native command admitting its remote.
func (b *egressBrokerT) actionVerdict(cmd EgressCommand, ep egressproxy.Endpoint, detection *EgressDetectionCitation) (bool, bool) {
	key := egressVerdictKey(cmd, cmd.EffectActionID(), ep, detection)
	if key == "" {
		return false, false
	}
	return b.verdict.Load(key)
}

// ruleOrPosture applies what decides a dial before any review: authored deny
// rules, package-execution scope, disabled approvals and escalating
// detections. Every other dial is the approval gate's, which weighs grants,
// configuration, first contact, exposure and ingestion under the posture.
func (b *egressBrokerT) ruleOrPosture(ctx context.Context, cmd EgressCommand, ep egressproxy.Endpoint, origin string) (allow, decided bool, reason string, rule *EgressUserRule, detection *EgressDetectionCitation) {
	// Authored denials take precedence over reusable approvals.
	if eval := currentRuleEval(); eval != nil {
		matched := eval(ctx, cmd, ep.Host)
		matchedRule := &EgressUserRule{
			Category: "host", Pattern: matched.Pattern, Subject: ep.Host,
			UnitID: matched.UnitID, PackID: matched.PackID, Scope: matched.Scope,
		}
		switch matched.Effect {
		case EgressRuleDeny:
			return false, true, "egress_rule_deny", matchedRule, nil
		case EgressRuleAsk:
			rule = matchedRule
		}
	}
	// Package execution denies undeclared destinations.
	if cmd.ReducedPackageExecution {
		if cmd.DeclaresHost(ep.Host) {
			return true, true, "", nil, nil
		}
		return false, true, "package_destination_undeclared", nil, nil
	}
	// Disabled approvals bypass the remaining ask-only checks.
	if approvalsDisabled(cmd) {
		return true, true, "", nil, nil
	}
	// Escalating detection matches become gate inputs.
	if src, posture := currentEgressDetection(cmd); src != nil {
		observation := EgressDetectionObservation{
			Endpoint: ep, Image: cmd.Image, CommandLine: cmd.CommandLine,
			SessionID: cmd.SessionID, ActionID: cmd.EffectActionID(),
			Origin: origin, DecisionStage: "pre_dial",
		}
		if m, ok := src.Match(observation); ok && src.Escalates(m, posture) {
			cit := m
			return false, false, "", rule, &cit
		}
	}
	// Below Strict the gate leaves a retrieval capability's dial to its own
	// contract, so without a rule asking it is decided here as there.
	if rule == nil && RetrievalDial(cmd, ep.Host) && EffectivePosture(cmd) != PostureAsk {
		return true, true, "", nil, nil
	}
	return false, false, "", rule, nil
}

// askOrCache coalesces and caches a verdict within one action.
func (b *egressBrokerT) askOrCache(ctx context.Context, cmd EgressCommand, attributed bool, actionID string, ep egressproxy.Endpoint, detection *EgressDetectionCitation) bool {
	b.mu.Lock()
	if !attributed {
		b.mu.Unlock()
		// Ask posture denies dials without session attribution.
		return EffectivePosture(cmd) != PostureAsk
	}
	key := egressVerdictKey(cmd, actionID, ep, detection)
	if key == "" {
		resolver := b.resolver
		b.mu.Unlock()
		if resolver == nil {
			return false
		}
		return resolver(ctx, cmd, ep, detection)
	}
	if v, ok := b.verdict.Load(key); ok {
		b.mu.Unlock()
		return v
	}
	if chs, parked := b.waiters[key]; parked {
		ch := make(chan bool, 1)
		b.waiters[key] = append(chs, ch)
		b.mu.Unlock()
		select {
		case v := <-ch:
			return v
		case <-ctx.Done():
			return false
		}
	}
	resolver := b.resolver
	if resolver == nil {
		b.verdict.Store(key, false)
		b.mu.Unlock()
		return false
	}
	b.waiters[key] = nil
	b.mu.Unlock()

	allow := resolver(ctx, cmd, ep, detection)
	b.mu.Lock()
	if allow || ctx.Err() == nil {
		b.verdict.Store(key, allow)
	}
	parked := b.waiters[key]
	delete(b.waiters, key)
	b.mu.Unlock()
	for _, ch := range parked {
		ch <- allow
	}
	return allow
}

func egressVerdictKey(cmd EgressCommand, actionID string, ep egressproxy.Endpoint, detection *EgressDetectionCitation) string {
	host := ep.Host
	actionID = strings.TrimSpace(actionID)
	if actionID == "" {
		return ""
	}
	// One declared-set verdict releases its sibling endpoints.
	if cmd.DeclaresHost(ep.Host) && len(cmd.DeclaredHosts) > 0 {
		digest, count := DeclaredHostsDigest(cmd.DeclaredHosts)
		if digest == "" {
			return ""
		}
		return fmt.Sprintf("declared\x00%s\x00%s\x00%s\x00%d", cmd.SessionID, actionID, digest, count)
	}
	// Endpoint verdict identity includes port and transport.
	if detection != nil {
		return fmt.Sprintf("detection\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%s\x00%s",
			cmd.SessionID, actionID, host, ep.Port, ep.Transport,
			detection.PackID, detection.RuleID, detection.Level)
	}
	return fmt.Sprintf("endpoint\x00%s\x00%s\x00%s\x00%d\x00%s",
		cmd.SessionID, actionID, host, ep.Port, ep.Transport)
}

type EgressDegraded struct {
	Reason string // stable machine reason; never includes tokens or socket paths
}

// runtimeProxyOptIn enables proxy variables for runtimes that require it.
var runtimeProxyOptIn = []string{
	"NODE_USE_ENV_PROXY=1",
}

// ProxyEnv returns the enabled proxy variables for a confined command.
//
// The value carries no credential and no per-action address, so two invocations
// of one command under one boundary get byte-identical environments. Identity is
// the caller's lineage, which the broker reads from the connection.
func ProxyEnv(c Confinement) []string {
	if c.ProxyAddr == "" {
		return nil
	}
	httpU := "http://" + c.ProxyAddr
	env := []string{
		"HTTP_PROXY=" + httpU,
		"HTTPS_PROXY=" + httpU,
		"http_proxy=" + httpU,
		"https_proxy=" + httpU,
	}
	if c.SocksProxyEnv && c.SocksProxyAddr != "" {
		socksU := "socks5h://" + c.SocksProxyAddr
		env = append(env, "ALL_PROXY="+socksU, "all_proxy="+socksU)
	}
	// Local HTTP remains mediated by the action lease.
	env = append(env, "NO_PROXY=", "no_proxy=")
	return append(env, runtimeProxyOptIn...)
}

// proxyEnvKeys prevent inherited proxy settings from bypassing the mode.
var proxyEnvKeys = buildProxyEnvKeys()

// ProxyEnvKeys returns the managed proxy variable names.
func ProxyEnvKeys() []string {
	out := make([]string, 0, len(proxyEnvKeys))
	for key := range proxyEnvKeys {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func buildProxyEnvKeys() map[string]struct{} {
	keys := map[string]struct{}{
		"HTTP_PROXY":  {},
		"HTTPS_PROXY": {},
		"ALL_PROXY":   {},
		"NO_PROXY":    {},
		"http_proxy":  {},
		"https_proxy": {},
		"all_proxy":   {},
		"no_proxy":    {},
	}
	for _, entry := range runtimeProxyOptIn {
		if key, _, ok := strings.Cut(entry, "="); ok {
			keys[key] = struct{}{}
		}
	}
	return keys
}

// WithoutProxyEnv removes ambient proxy routes.
func WithoutProxyEnv(base []string) []string {
	if len(base) == 0 {
		return nil
	}
	out := make([]string, 0, len(base))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, blocked := proxyEnvKeys[key]; blocked {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// OverlayEnv replaces matching base entries because getenv uses the first match.
func OverlayEnv(base, overrides []string) []string {
	if len(overrides) == 0 {
		return base
	}
	keys := make(map[string]struct{}, len(overrides))
	for _, entry := range overrides {
		key, _, ok := strings.Cut(entry, "=")
		if ok && key != "" {
			keys[key] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := keys[key]; replaced {
			continue
		}
		out = append(out, entry)
	}
	return append(out, overrides...)
}

// ProcessEnvironment constructs the confined child environment.
func ProcessEnvironment(base []string, c Confinement) []string {
	clean := WithoutProxyEnv(base)
	if c.Network == NetworkProxyOnly {
		clean = OverlayEnv(clean, ProxyEnv(c))
	}
	return withXcrunCacheEnv(clean, c, platformRealization)
}

// withXcrunCacheEnv redirects Apple's xcrun lookup cache out of
// DARWIN_USER_TEMP_DIR into a confined writable root so cold developer shims
// do not attempt shared-temp cache writes under Seatbelt.
func withXcrunCacheEnv(env []string, c Confinement, platform realization) []string {
	if !platform.xcrunCache {
		return env
	}
	return applyDarwinXcrunCacheEnv(env, c, platformUserCache())
}

func applyDarwinXcrunCacheEnv(env []string, c Confinement, userCache string) []string {
	if c.HostExecution {
		return env
	}
	for _, entry := range env {
		if key, val, ok := strings.Cut(entry, "="); ok && key == "xcrun_db" && strings.TrimSpace(val) != "" {
			return env
		}
	}
	dbPath := darwinXcrunDBPath(c, userCache)
	if dbPath == "" {
		return env
	}
	return OverlayEnv(env, []string{"xcrun_db=" + dbPath})
}

func canonicalAbsRoot(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return ""
	}
	resolved, ok := fspath.CanonicalPathOrMissing(trimmed)
	if !ok || !filepath.IsAbs(resolved) {
		return ""
	}
	return resolved
}

func darwinXcrunDBPath(c Confinement, userCache string) string {
	if scratch := canonicalAbsRoot(c.Workspaces.SessionScratch); scratch != "" {
		return filepath.Join(scratch, "xcrun_db")
	}
	if cache := canonicalAbsRoot(userCache); cache != "" {
		return filepath.Join(cache, "paintedwolf-xcrun_db")
	}
	return ""
}

// EnvironmentBoundary supplies the broker addresses before a program expands
// variables. It registers no action; launches still bind their own leases.
func EnvironmentBoundary(c Confinement) (Confinement, error) {
	if c.Network != NetworkProxyOnly || c.ProxyAddr != "" {
		return c, nil
	}
	addrs, err := brokerAddrs()
	if err != nil {
		return c, err
	}
	c.ProxyAddr, c.SocksProxyAddr = addrs.HTTP, addrs.SOCKS
	return c, nil
}

// GitSSHEnv returns mediated SSH environment variables using the shared SOCKS listener.
func GitSSHEnv(c Confinement, selfPath, knownHosts string) []string {
	if c.SocksProxyAddr == "" {
		return nil
	}
	return gitSSHEnv(c, selfPath, knownHosts, "LYCAON_SOCKS_PROXY="+c.SocksProxyAddr)
}

// ManagedGitSSHEnv returns mediated SSH environment variables bound to a per-launch service socket.
func ManagedGitSSHEnv(c Confinement, selfPath, knownHosts, socketPath string) []string {
	socketPath = strings.TrimSpace(socketPath)
	if socketPath == "" {
		return nil
	}
	return gitSSHEnv(c, selfPath, knownHosts, githelper.SSHSocketEnv+"="+socketPath)
}

func gitSSHEnv(c Confinement, selfPath, knownHosts, transportEntry string) []string {
	if c.Network != NetworkProxyOnly || transportEntry == "" {
		return nil
	}
	selfPath = strings.TrimSpace(selfPath)
	knownHosts = strings.TrimSpace(knownHosts)
	if selfPath == "" || knownHosts == "" {
		return nil
	}
	// Each shell layer receives its own quoting.
	proxyCmd := shellQuote(selfPath) + " ssh-proxy-command %h %p"
	// The host mirror supplies read-only key verification.
	knownHostsFiles := sshConfigPath(knownHosts)
	if mirror := hostKnownHostsMirror(); mirror != "" {
		knownHostsFiles += " " + sshConfigPath(mirror)
	}
	sshCmd := strings.Join([]string{
		"ssh", "-F", "/dev/null",
		"-o", shellQuote("StrictHostKeyChecking=accept-new"),
		"-o", shellQuote("UserKnownHostsFile=" + knownHostsFiles),
		"-o", shellQuote("GlobalKnownHostsFile=/dev/null"),
		"-o", shellQuote("ProxyCommand=" + proxyCmd),
	}, " ")
	return []string{
		"GIT_SSH_COMMAND=" + sshCmd,
		transportEntry,
		"LYCAON_SSH_KNOWN_HOSTS=" + knownHosts,
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
