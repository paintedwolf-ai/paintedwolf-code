package confine

import (
	"github.com/lycaon/lycaon/internal/socketref"
	"path/filepath"
	"slices"
	"strings"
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
	// ControlPlaneSubject identifies an exact protected file that may be reviewed.
	ControlPlaneSubject ControlPlaneSubject `json:"-"`
	// CreatesDirectory records observed directory creation intent.
	CreatesDirectory bool `json:"-"`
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

// add records r and reports whether it is newly listed.
func (l *refusalLedger) add(r SandboxRefusal) (listed bool) {
	if known := l.repeat(r.identity(), r.Count); known != nil {
		if r.OwnSocketReferenceAvailable && !known.OwnSocketReferenceAvailable {
			known.OwnSocketReferenceAvailable, known.OwnSocketReference = true, r.OwnSocketReference
		}
		if strings.HasSuffix(r.Target, truncatedReportSuffix) {
			// Two targets can be cut to the same text.
			l.SandboxRefusals = l.Losing(WitnessIncomplete)
		}
		return false
	}
	switch {
	case len(l.Refusals) < maxActionRefusals:
		l.Refusals, listed = append(l.Refusals, r), true
	case len(l.Omitted) < maxOmittedRefusals:
		l.Omitted = append(l.Omitted, r)
	default:
		l.SandboxRefusals = l.Losing(WitnessIncomplete)
		return false
	}
	if l.at == nil {
		l.at = map[refusalIdentity]int{}
	}
	l.at[r.identity()] = len(l.at)
	return listed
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
			Path:       r.Target,
			Access:     access,
			Layer:      r.Layer,
			Grant:      r.Grant,
			Folder:     r.CreatesDirectory,
			Operations: []string{r.Operation},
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
	// Grant is the path the layer's recovery asks for; empty when terminal.
	Grant      string
	Folder     bool
	Operations []string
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
			r.Recovery, r.Grant, r.Layer, r.ControlPlaneSubject = RecoverNone, "", "", ""
		case RecoverLocalListen, RecoverProcessControl, RecoverOutboundPort, RecoverHostExecution, RecoverNestedSandbox, RecoverNone:
			// These recoveries do not grant a path from the truncated target.
		}
	}
	return r
}

func routeOperation(rules FilesystemRules, operation, target string) SandboxRefusal {
	r := SandboxRefusal{Operation: operation, Target: target}
	if isHarmlessRefusal(operation, target) || isBenignRuntimeProbe(operation, target) {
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
		r.Recovery = RecoverOutboundPort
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
	r.Layer = verdict.Layer
	recovery := verdict.Layer.Recovery()
	if recovery.Terminal() {
		return routeControlPlaneFileRefusal(r, access)
	}
	r.Recovery = RefusalRecovery(recovery.Capability)
	r.Grant = recovery.GrantPath(r.Target, rules.roots...)
	return r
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

// isBenignRuntimeProbe identifies opportunistic OS and runtime startup probes
// (system resolver/NSS sockets, Git's fsmonitor daemon, Linux /proc/<pid>/coredump_filter
// tuning, and HotSpot's /tmp/hsperfdata_<user>/<pid> perf-data file) that the
// confinement boundary keeps refusing and that programs ignore when refused.
func isBenignRuntimeProbe(operation, target string) bool {
	if operation == "network-outbound" {
		return isBenignSocketProbe(target)
	}
	if operation == fileWriteCreateOperation {
		return isProcCoredumpFilter(target) || isJVMPerfDataPath(target)
	}
	return isAppKitStartupProbe(operation, target)
}

// isAppKitStartupProbe identifies the services every AppKit process registers
// and the input-source preference it reads while starting. An app opens its
// window and renders when they are refused.
func isAppKitStartupProbe(operation, target string) bool {
	switch operation {
	case "mach-register":
		switch strings.TrimSuffix(target, " (per-pid)") {
		case "com.apple.axserver", "com.apple.coredrag", "com.apple.tsm.portname":
			return true
		}
	case "user-preference-read":
		return target == "com.apple.hitoolbox"
	}
	return false
}

// isBenignSocketProbe identifies local sockets that confined processes probe
// opportunistically (system DNS/NSS resolvers, the macOS log and Git's fsmonitor daemon) and
// that cannot be opened via socket_paths.
func isBenignSocketProbe(target string) bool {
	return slices.Contains(systemResolverSocketPaths, target) ||
		target == "/var/run/syslog" ||
		target == "/private/var/run/syslog" ||
		target == "/run/nscd/socket" ||
		target == "/var/run/nscd/socket" ||
		target == "fsmonitor--daemon.ipc" ||
		strings.HasSuffix(target, "/fsmonitor--daemon.ipc")
}

func isProcCoredumpFilter(target string) bool {
	rest, ok := strings.CutPrefix(target, "/proc/")
	if !ok {
		return false
	}
	pid, ok := strings.CutSuffix(rest, "/coredump_filter")
	return ok && isASCIIDigits(pid)
}

func isJVMPerfDataPath(target string) bool {
	rest, ok := strings.CutPrefix(target, "/tmp/hsperfdata_")
	if !ok || rest == "" {
		return false
	}
	user, pid, hasSlash := strings.Cut(rest, "/")
	if user == "" {
		return false
	}
	if !hasSlash {
		return true
	}
	return isASCIIDigits(pid)
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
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
	case FloorReadConfigured, FloorReadKeyMaterial, FloorProtected:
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

// UnansweredRefusals are the refusals no answered review covers.
func (o Observation) UnansweredRefusals() SandboxRefusals {
	if len(o.Reviews) == 0 {
		return o.Refusals
	}
	out := o.Refusals
	out.Refusals = slices.DeleteFunc(slices.Clone(o.Refusals.Refusals), func(refusal SandboxRefusal) bool {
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
