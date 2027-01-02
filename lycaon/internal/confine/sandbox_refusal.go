package confine

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/socketref"
)

// SandboxRefusal is one operation the kernel refused a process of an action.
// Repeated observations of the same operation, target, and creation kind fold into Count.
type SandboxRefusal struct {
	// Operation is the kernel's name for the refused operation.
	Operation string `json:"operation"`
	// Target is the path, socket, or port the kernel named; empty when it named none.
	Target string `json:"target,omitempty"`
	// Process is the executable name of the first refused process.
	Process string `json:"process"`
	Count   int    `json:"count"`
	// Recovery names what can open the operation.
	Recovery RefusalRecovery `json:"recovery"`
	// Grant is the value the recovery's capability names; empty when it takes none.
	Grant string `json:"grant,omitempty"`
	// Layer is the filesystem layer that refused a path.
	Layer FloorLayer `json:"-"`
	// PathRule is the person's path rule that decided, as they wrote it.
	PathRule string `json:"-"`
	// ProjectRule is the project's own rule that decided.
	ProjectRule *pathrule.Rule `json:"-"`
	// ControlPlaneSubject identifies an exact protected file that may be reviewed.
	ControlPlaneSubject ControlPlaneSubject `json:"-"`
	// CreatesDirectory records observed directory creation intent.
	CreatesDirectory bool `json:"-"`
	// OneUseTempPath records a kernel refusal on a per-run generated temporary
	// path or an unlinked kernel path (" (deleted)"), where approving that exact
	// path cannot admit the next run.
	OneUseTempPath bool `json:"-"`
	// ProjectFolder is set when only the name was refused, as project
	// configuration is read through it.
	ProjectFolder *ProjectFolderRefusal `json:"-"`
	// OwnSocketReferenceAvailable reports that a refused raw-path connect targeted
	// a socket in the launch's OwnSockets that can be reached by reference without review.
	OwnSocketReferenceAvailable bool `json:"own_socket_reference_available,omitempty"`
	// OwnSocketReference is the exact {{paintedwolf-socket:...}} reference string
	// when OwnSocketReferenceAvailable is true.
	OwnSocketReference string `json:"own_socket_reference,omitempty"`
	// PeerRefusal records the typed reason a retained-socket relay refused a peer.
	PeerRefusal socketref.PeerRefusalReason `json:"peer_refusal,omitempty"`
}

// ReviewsDirectoryCreation reports when a known mkdir can receive ordinary exact-folder review.
func (r SandboxRefusal) ReviewsDirectoryCreation() bool {
	return r.CreatesDirectory && r.Recovery == RecoverWriteRoot &&
		(r.Layer == FloorOutsideWriteRoots || r.Layer == FloorBaseline)
}

const fileWriteCreateOperation = "file-write-create"

// RefusalRecovery identifies the capability that permits a refused operation.
type RefusalRecovery string

const (
	RecoverWriteRoot       RefusalRecovery = "write_root"
	RecoverReadPath        RefusalRecovery = "read_path"
	RecoverCredentialStore RefusalRecovery = "credential_store"
	RecoverSocketPath      RefusalRecovery = "socket_paths"
	RecoverLocalListen     RefusalRecovery = "local_listen"
	RecoverProcessControl  RefusalRecovery = "process_control"
	// RecoverOutboundPort covers a connection the kernel names only by port:
	// loopback_connect opens it on this machine, direct_ip elsewhere.
	RecoverOutboundPort RefusalRecovery = "loopback_connect_or_direct_ip"
	// RecoverHostExecution is an operation no sandbox capability admits.
	RecoverHostExecution RefusalRecovery = "host_execution"
	// RecoverNestedSandbox is a process attempting to initialize its own
	// sandbox inside the host sandbox (forbidden-sandbox-reinit); no sandbox
	// permission opens it.
	RecoverNestedSandbox RefusalRecovery = "nested_sandbox"
	// RecoverNone is a floor no approval opens.
	RecoverNone RefusalRecovery = "none"
)

// RefusalWitness states how completely the kernel's reports cover an action.
type RefusalWitness string

const (
	// WitnessKernel means no reporting gap was detected; silent loss remains possible.
	WitnessKernel RefusalWitness = "kernel"
	// WitnessIncomplete marks a stream gap, reported loss, or failed settle probe.
	WitnessIncomplete RefusalWitness = "incomplete"
	// WitnessUnavailable means this host cannot read kernel refusal reports.
	WitnessUnavailable RefusalWitness = "unavailable"
)

// SandboxRefusals is what the kernel reported refusing one action.
type SandboxRefusals struct {
	Witness  RefusalWitness
	Refusals []SandboxRefusal
	// Omitted holds distinct refusals past the listed bound.
	Omitted []SandboxRefusal
	// Lost means some refusals were neither listed nor held here: the host's
	// reports broke off, could not be read or passed both bounds. A refusal this
	// platform never reports is not one of them.
	Lost bool
}

// Counted returns how many distinct refusals were reported, or nil when
// some were lost.
func (s SandboxRefusals) Counted() *int {
	if s.Lost {
		return nil
	}
	return new(len(s.Refusals) + len(s.Omitted))
}

// Losing is s after some reports did not reach it, seen by a host whose
// witness is now at best to.
func (s SandboxRefusals) Losing(to RefusalWitness) SandboxRefusals {
	s.Lost, s.Witness = true, mergeWitness(s.Witness, to)
	return s
}

// Merge folds another stage's refusal reports into s. A refusal both report
// counts once.
func (s SandboxRefusals) Merge(other SandboxRefusals) SandboxRefusals {
	var out refusalLedger
	for _, part := range []SandboxRefusals{s, other} {
		out.Witness, out.Lost = mergeWitness(out.Witness, part.Witness), out.Lost || part.Lost
		for _, r := range slices.Concat(part.Refusals, part.Omitted) {
			out.add(r)
		}
	}
	return out.SandboxRefusals
}

// refusalLedger gathers distinct refusals. It lists the first, holds a bounded
// number more, and what passes both bounds is lost.
type refusalLedger struct {
	SandboxRefusals
	at map[refusalIdentity]int
}

type refusalIdentity struct {
	operation, target string
	createsDirectory  bool
	peerRefusal       socketref.PeerRefusalReason
}

func (r SandboxRefusal) identity() refusalIdentity {
	return refusalIdentity{r.Operation, r.Target, r.CreatesDirectory, r.PeerRefusal}
}

// Same reports whether both are the same refused operation on the same target.
func (r SandboxRefusal) Same(other SandboxRefusal) bool { return r.identity() == other.identity() }

// repeat counts n more reports of a refusal the ledger has, and returns nil for
// one it does not have.
func (l *refusalLedger) repeat(id refusalIdentity, n int) *SandboxRefusal {
	i, seen := l.at[id]
	if !seen {
		return nil
	}
	list := l.Refusals
	if i >= len(list) {
		list, i = l.Omitted, i-len(list)
	}
	known := &list[i]
	known.Count += n
	return known
}

func (l *refusalLedger) add(r SandboxRefusal) {
	if known := l.repeat(r.identity(), r.Count); known != nil {
		if r.OwnSocketReferenceAvailable && !known.OwnSocketReferenceAvailable {
			known.OwnSocketReferenceAvailable, known.OwnSocketReference = true, r.OwnSocketReference
		}
		if strings.HasSuffix(r.Target, truncatedReportSuffix) {
			// Two targets can be cut to the same text.
			l.SandboxRefusals = l.Losing(WitnessIncomplete)
		}
		return
	}
	switch {
	case len(l.Refusals) < maxActionRefusals:
		l.Refusals = append(l.Refusals, r)
	case len(l.Omitted) < maxOmittedRefusals:
		l.Omitted = append(l.Omitted, r)
	default:
		l.SandboxRefusals = l.Losing(WitnessIncomplete)
		return
	}
	if l.at == nil {
		l.at = map[refusalIdentity]int{}
	}
	l.at[r.identity()] = len(l.at)
}

func mergeWitness(a, b RefusalWitness) RefusalWitness {
	switch {
	case a == WitnessUnavailable || b == WitnessUnavailable:
		return WitnessUnavailable
	case a == WitnessIncomplete || b == WitnessIncomplete:
		return WitnessIncomplete
	case a == WitnessKernel || b == WitnessKernel:
		return WitnessKernel
	default:
		return ""
	}
}

// Paths returns the refused filesystem paths for access, with the grant their
// layer's recovery names.
func (s SandboxRefusals) Paths(access FilesystemAccess) []BoundaryPath {
	var out []BoundaryPath
	seen := map[string]int{}
	for _, r := range s.Refusals {
		if operationAccess(r.Operation) != access || r.Layer == "" {
			continue
		}
		if idx, ok := seen[r.Target]; ok {
			if !slices.Contains(out[idx].Operations, r.Operation) {
				out[idx].Operations = append(out[idx].Operations, r.Operation)
			}
			if r.CreatesDirectory {
				out[idx].Folder = true
			}
			continue
		}
		seen[r.Target] = len(out)
		out = append(out, BoundaryPath{
			Path:           r.Target,
			Access:         access,
			Layer:          r.Layer,
			PathRule:       r.PathRule,
			ProjectRule:    r.ProjectRule,
			Grant:          r.Grant,
			Folder:         r.CreatesDirectory,
			OneUseTempPath: r.OneUseTempPath,
			Operations:     []string{r.Operation},
		})
	}
	return out
}

// With returns the refusals whose recovery is one of recoveries.
func (s SandboxRefusals) With(recoveries ...RefusalRecovery) []SandboxRefusal {
	var out []SandboxRefusal
	for _, r := range s.Refusals {
		for _, want := range recoveries {
			if r.Recovery == want {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// CredentialStorePaths returns the unique refused targets whose recovery is
// credential_store.
func (s SandboxRefusals) CredentialStorePaths() []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range s.Refusals {
		if r.Recovery != RecoverCredentialStore && r.Layer != FloorReadCredentialStore {
			continue
		}
		target := r.Target
		if target == "" {
			target = r.Grant
		}
		if target == "" || seen[target] {
			continue
		}
		seen[target] = true
		out = append(out, target)
	}
	return out
}

// Display is the refusal as copy quotes it: operation, target, and process.
func (r SandboxRefusal) Display() string {
	text := r.Operation
	if r.Target != "" {
		text += " " + r.Target
	}
	if r.Process != "" {
		text += " (" + r.Process + ")"
	}
	return text
}

// Port is the port a network refusal names; empty for any other target.
// The kernel names network peers as `remote:<address>:<port>` and listeners
// as `local:<address>:<port>`.
func (r SandboxRefusal) Port() string {
	rest, ok := strings.CutPrefix(r.Target, "remote:")
	if !ok {
		rest, ok = strings.CutPrefix(r.Target, "local:")
	}
	if !ok {
		return ""
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return ""
	}
	return rest[i+1:]
}

// BoundaryPath is a filesystem path the applied boundary refused.
type BoundaryPath struct {
	Path   string
	Access FilesystemAccess
	Layer  FloorLayer
	// PathRule is the person's path rule that decided.
	PathRule string
	// ProjectRule is the project's own rule that decided.
	ProjectRule *pathrule.Rule
	// Grant is the path the layer's recovery asks for; empty when terminal.
	Grant          string
	Folder         bool
	OneUseTempPath bool
	Operations     []string
}

// RouteRefusal classifies a kernel refusal against the run's applied filesystem rules.
// Paths already allowed by the run's rules route to RecoverNone.
func (r FilesystemRules) RouteRefusal(operation, target string) SandboxRefusal {
	return routeRefusal(r, operation, target, false)
}

// routeRefusal derives recovery from applied rules; truncated targets get no path grant.
func routeRefusal(rules FilesystemRules, operation, target string, truncated bool) SandboxRefusal {
	r := routeOperation(rules, operation, target)
	if truncated {
		r.Target += truncatedReportSuffix
		switch r.Recovery {
		case RecoverWriteRoot, RecoverReadPath, RecoverCredentialStore, RecoverSocketPath:
			r.Recovery, r.Grant, r.Layer, r.PathRule, r.ProjectRule, r.ControlPlaneSubject = RecoverNone, "", "", "", nil, ""
		case RecoverLocalListen, RecoverProcessControl, RecoverOutboundPort, RecoverHostExecution, RecoverNestedSandbox, RecoverNone:
			// These recoveries do not grant a path from the truncated target.
		}
	}
	return r
}

func routeOperation(rules FilesystemRules, operation, target string) SandboxRefusal {
	r := SandboxRefusal{Operation: operation, Target: target}
	if isHarmlessRefusal(operation, target) {
		r.Recovery = RecoverNone
		return r
	}
	if access := operationAccess(operation); access != "" {
		return routeFilesystemRefusal(rules, r, access)
	}
	switch {
	case operation == forbiddenSandboxReinitOp:
		r.Recovery = RecoverNestedSandbox
	case operation == "network-outbound" && strings.HasPrefix(target, "/") && isSessionDBusSocketTarget(target):
		r.Recovery, r.Grant = RecoverCredentialStore, target
	case operation == "network-outbound" && strings.HasPrefix(target, "/"):
		r.Recovery, r.Grant = RecoverSocketPath, target
	case operation == "network-outbound":
		if port, ok := parseUint16Port(r.Port()); !ok || port == 0 || slices.Contains(rules.view.DeniedLoopbackPorts, port) {
			r.Recovery = RecoverNone
		} else {
			r.Recovery = RecoverOutboundPort
		}
	case operation == "network-bind" && strings.HasPrefix(target, "/"):
		// Pathname listeners are confined to session scratch.
		r.Recovery = RecoverHostExecution
	case operation == "network-bind", operation == "network-inbound":
		r.Recovery = RecoverLocalListen
	case operation == "signal":
		r.Recovery = RecoverProcessControl
	case operation == "system-info", operation == "system-socket" && isStateObservationSocket(target):
		r.Recovery = RecoverNone
	default:
		r.Recovery = RecoverHostExecution
	}
	return r
}

func routeFilesystemRefusal(rules FilesystemRules, r SandboxRefusal, access FilesystemAccess) SandboxRefusal {
	r.Recovery = RecoverNone
	verdict := rules.verdict(access, r.Target, r.Operation)
	if verdict.Allowed {
		// The rendered rules admit the path, so no grant would change the answer.
		return r
	}
	r.Layer, r.PathRule, r.ProjectRule = verdict.Layer, verdict.PathRule, verdict.ProjectRule
	if rules.staging != "" && PathAtOrUnder(r.Target, rules.staging) {
		return r
	}
	recovery := verdict.Layer.Recovery()
	if recovery.Terminal() {
		return routeControlPlaneFileRefusal(r, access)
	}
	// On Linux, the kernel appends " (deleted)" to reported paths of unlinked
	// files; on macOS, Foundation creates one-use TemporaryItems/NSIRD_* dirs.
	// Neither can be admitted on a later run by approving that exact path.
	if IsOneUseTempPath(r.Target) || strings.HasSuffix(r.Target, " (deleted)") {
		r.OneUseTempPath = true
		return r
	}
	r.Recovery = RefusalRecovery(recovery.Capability)
	r.Grant = recovery.GrantPath(r.Target, rules.roots...)
	if (r.Recovery == RecoverWriteRoot || r.Recovery == RecoverReadPath) && !rules.grantAdmits(access, r.Layer, r.Grant, r.Target, r.Operation) {
		r.Recovery = RecoverNone
		r.Grant = ""
	}
	return r
}

// IsOneUseTempPath reports a macOS Foundation NSItemReplacementDirectory path
// (TemporaryItems/NSIRD_<process>_<random>) created anew for each atomic save.
// Because macOS generates a fresh directory name on every run, approving that
// exact path cannot admit the next run.
func IsOneUseTempPath(path string) bool {
	if path == "" {
		return false
	}
	slash := filepath.ToSlash(filepath.Clean(path))
	return strings.Contains(slash, "/TemporaryItems/NSIRD_")
}

func parseUint16Port(s string) (uint16, bool) {
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, false
	}
	return uint16(n), true
}

// Protected operations beyond exact file data access retain the denied outcome.
func routeControlPlaneFileRefusal(r SandboxRefusal, access FilesystemAccess) SandboxRefusal {
	var recovery RefusalRecovery
	switch {
	case r.Layer == FloorReadControlPlane && r.Operation == "file-read-data":
		recovery = RecoverReadPath
	case r.Layer == FloorControlPlane && (r.Operation == "file-write-data" || r.Operation == fileWriteCreateOperation):
		recovery = RecoverWriteRoot
	default:
		return r
	}
	binding, err := CaptureControlPlaneAccess(r.Target, access, ControlPlaneAccessScope{})
	if err != nil || !binding.ReviewComplete() || binding.Subject != ControlPlaneStateTree && binding.Subject != ControlPlanePlacement {
		return r
	}
	r.Recovery, r.Grant, r.ControlPlaneSubject = recovery, binding.Path, binding.Subject
	return r
}

// The kernel answers a refused system-info query with redacted values instead
// of failing it. Programs open routing (AF_ROUTE) and kernel control or event
// (AF_SYSTEM) sockets to read interface state and continue without them; the
// controls that change state need root, which host execution does not grant.
const (
	socketFamilyRoute  = "17"
	socketFamilySystem = "32"
)

// isStateObservationSocket reads the family from the kernel's
// `domain:<n> type:<n> protocol:<n>` system-socket target.
func isStateObservationSocket(target string) bool {
	for field := range strings.FieldsSeq(target) {
		if family, ok := strings.CutPrefix(field, "domain:"); ok {
			return family == socketFamilyRoute || family == socketFamilySystem
		}
	}
	return false
}

// operationAccess classifies the kernel's filesystem operations; empty for
// any other operation.
func operationAccess(operation string) FilesystemAccess {
	switch {
	case strings.HasPrefix(operation, "file-read"):
		return AccessRead
	case strings.HasPrefix(operation, "file-write"), operation == "file-link":
		return AccessWrite
	default:
		return ""
	}
}

// AccessReviewAnswer is how a review of refused access stands.
type AccessReviewAnswer string

const (
	AccessApproved AccessReviewAnswer = "approved"
	AccessDeclined AccessReviewAnswer = "declined"
	AccessPending  AccessReviewAnswer = "pending"
)

// AccessReview is the answer to the review of one refused path. A review that
// ended without a decision has none.
type AccessReview struct {
	Access FilesystemAccess
	// Path is the refusal's ReviewPath.
	Path   string
	Answer AccessReviewAnswer
	// Guidance is direction the person attached to a declined review.
	Guidance string
}

// ReviewPath is the path a review of the refusal names; empty when no
// after-refusal review covers it.
func (r SandboxRefusal) ReviewPath() string {
	if r.Recovery != RecoverWriteRoot && r.Recovery != RecoverReadPath ||
		!filepath.IsAbs(r.Target) || strings.HasSuffix(r.Target, " (deleted)") {
		return ""
	}
	switch r.Layer {
	case FloorReadConfigured, FloorReadKeyMaterial, FloorProtected, FloorPathRuleRead, FloorPathRuleWrite:
		return r.Target
	case FloorOutsideWriteRoots, FloorBaseline:
		if r.ReviewsDirectoryCreation() {
			return r.Target
		}
		return r.Layer.Recovery().GrantPath(r.Target)
	default:
		return ""
	}
}

// ReviewAccess is the access a review of the refusal grants.
func (r SandboxRefusal) ReviewAccess() FilesystemAccess {
	if r.Recovery == RecoverReadPath {
		return AccessRead
	}
	return AccessWrite
}

// Unanswered leaves out the refusals that an answered review covers.
func (o Observation) Unanswered(refusals SandboxRefusals) SandboxRefusals {
	if len(o.Reviews) == 0 {
		return refusals
	}
	out := refusals
	out.Refusals = slices.DeleteFunc(slices.Clone(refusals.Refusals), func(refusal SandboxRefusal) bool {
		path := refusal.ReviewPath()
		return path != "" && slices.ContainsFunc(o.Reviews, func(review AccessReview) bool {
			return review.Path == path && review.Access == refusal.ReviewAccess()
		})
	})
	return out
}

func mergeReviews(a, b []AccessReview) []AccessReview {
	out := slices.Clone(a)
	for _, review := range b {
		if !slices.Contains(out, review) {
			out = append(out, review)
		}
	}
	return out
}
