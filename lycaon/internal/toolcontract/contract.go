// Package toolcontract defines catalog-compiled execution facts.
package toolcontract

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/scratch"
)

// BatchPolicy controls sibling calls in one assistant tool-call slice.
type BatchPolicy uint8

const (
	BatchSerial BatchPolicy = iota
	BatchShared
	BatchSameTool
)

// String returns the catalog batch value.
func (p BatchPolicy) String() string {
	switch p {
	case BatchShared:
		return nativemanifest.BatchShared
	case BatchSameTool:
		return nativemanifest.BatchSameTool
	default:
		return nativemanifest.BatchSerial
	}
}

// TurnOrder positions control tools in an assistant batch.
type TurnOrder uint8

const (
	TurnOrderNormal TurnOrder = iota
	TurnOrderLate
	TurnOrderTerminal
)

// String returns the catalog order value.
func (o TurnOrder) String() string {
	switch o {
	case TurnOrderLate:
		return nativemanifest.TurnOrderLate
	case TurnOrderTerminal:
		return nativemanifest.TurnOrderTerminal
	default:
		return nativemanifest.TurnOrderNormal
	}
}

// Lifecycle describes the invoked subsystem's durability boundary.
type Lifecycle uint8

const (
	LifecycleReadOnly Lifecycle = iota
	LifecycleDBTransaction
	LifecycleJournaledMutation
	LifecycleDurableJob
	LifecycleEffectAttempt
	LifecycleEphemeralControl
)

// String returns the catalog lifecycle value.
func (l Lifecycle) String() string {
	switch l {
	case LifecycleDBTransaction:
		return nativemanifest.LifecycleDBTransaction
	case LifecycleJournaledMutation:
		return nativemanifest.LifecycleJournaledMutation
	case LifecycleDurableJob:
		return nativemanifest.LifecycleDurableJob
	case LifecycleEffectAttempt:
		return nativemanifest.LifecycleEffectAttempt
	case LifecycleEphemeralControl:
		return nativemanifest.LifecycleEphemeralControl
	default:
		return nativemanifest.LifecycleReadOnly
	}
}

// Reversibility describes the recovery posture shown for an action.
type Reversibility uint8

const (
	ReversibilityReversible Reversibility = iota
	ReversibilityRecoverable
	ReversibilityIrreversible
)

// String returns the catalog reversibility value.
func (r Reversibility) String() string {
	switch r {
	case ReversibilityRecoverable:
		return nativemanifest.TierRecoverable
	case ReversibilityIrreversible:
		return nativemanifest.TierIrreversible
	default:
		return nativemanifest.TierReversible
	}
}

// Capability is a generated execution surface.
type Capability uint32

const (
	CapabilityHostResource Capability = 1 << iota
	CapabilitySocket
	CapabilityDirectIP
	CapabilityLocalListen
	CapabilityLoopbackConnect
	CapabilityTerminalCapture
	CapabilityWriteRoot
	CapabilityReadPath
	CapabilityPackageExecution
	CapabilityHeldTerminalInput
	CapabilityFileChange
	CapabilityProcessControl
	CapabilityCredentialStore
	CapabilityHostExecution
)

// CapabilityRequestParser parses capability_request field values. Refusal is
// the caller's refusal type: a parse step returns nil when it recorded its
// field's capability, or the refusal. Every field table entry names its method,
// so a field cannot be declared without a parse step.
type CapabilityRequestParser[Refusal any] interface {
	HostResources(raw any) Refusal
	SocketPaths(raw any) Refusal
	ProcessControl(raw any) Refusal
	CredentialStore(raw any) Refusal
	HostExecution(raw any) Refusal
	DirectIP(raw any) Refusal
	LocalListen(raw any) Refusal
	LoopbackConnect(raw any) Refusal
	WriteRoot(raw any) Refusal
	ReadPath(raw any) Refusal
}

// CapabilityRequestField is one capability_request key, the capability it
// requests and its parse step.
type CapabilityRequestField[Refusal any] struct {
	Field      string
	Capability Capability
	Name       string
	Parse      func(CapabilityRequestParser[Refusal], any) Refusal
}

// CapabilityRequestFieldTable defines the ordered capability_request keys;
// every other list of request fields derives from it.
func CapabilityRequestFieldTable[Refusal any]() []CapabilityRequestField[Refusal] {
	return []CapabilityRequestField[Refusal]{
		{"host_resources", CapabilityHostResource, "host_resource", CapabilityRequestParser[Refusal].HostResources},
		{"socket_paths", CapabilitySocket, "socket", CapabilityRequestParser[Refusal].SocketPaths},
		{"process_control", CapabilityProcessControl, "process_control", CapabilityRequestParser[Refusal].ProcessControl},
		{"credential_store", CapabilityCredentialStore, "credential_store", CapabilityRequestParser[Refusal].CredentialStore},
		{"host_execution", CapabilityHostExecution, "host_execution", CapabilityRequestParser[Refusal].HostExecution},
		{"direct_ip", CapabilityDirectIP, "direct_ip", CapabilityRequestParser[Refusal].DirectIP},
		{"local_listen", CapabilityLocalListen, "local_listen", CapabilityRequestParser[Refusal].LocalListen},
		{"loopback_connect", CapabilityLoopbackConnect, "loopback_connect", CapabilityRequestParser[Refusal].LoopbackConnect},
		{"write_root", CapabilityWriteRoot, "write_root", CapabilityRequestParser[Refusal].WriteRoot},
		{"read_path", CapabilityReadPath, "read_path", CapabilityRequestParser[Refusal].ReadPath},
	}
}

// capabilityRequestFieldIndex serves name and capability lookups.
var capabilityRequestFieldIndex = CapabilityRequestFieldTable[any]()

// Name returns the declared capability name for a single capability bit.
func (c Capability) Name() string {
	for _, entry := range capabilityRequestFieldIndex {
		if entry.Capability == c {
			return entry.Name
		}
	}
	if c == CapabilityTerminalCapture {
		return "terminal_capture"
	}
	return ""
}

// CapabilityRequestFields returns the structured capability_request keys.
func CapabilityRequestFields() []string {
	fields := make([]string, 0, len(capabilityRequestFieldIndex))
	for _, entry := range capabilityRequestFieldIndex {
		fields = append(fields, entry.Field)
	}
	return fields
}

// CapabilityForRequestField returns the capability a capability_request key
// requests.
func CapabilityForRequestField(name string) (Capability, bool) {
	for _, entry := range capabilityRequestFieldIndex {
		if entry.Field == name {
			return entry.Capability, true
		}
	}
	return 0, false
}

// IsCapabilityRequestField reports whether name is a capability_request key.
func IsCapabilityRequestField(name string) bool {
	for _, entry := range capabilityRequestFieldIndex {
		if entry.Field == name {
			return true
		}
	}
	return false
}

// Contract is the compiled runtime projection for one tool.
type Contract struct {
	Owner                 string
	Reversibility         Reversibility
	Batch                 BatchPolicy
	BatchOptInArg         string
	BatchConcurrencyLimit int
	BatchSerialWhenArg    string
	Order                 TurnOrder
	Lifecycle             Lifecycle
	AskAllowed            bool
	Capabilities          Capability
	// ChunkablePayload allows argument payloads to be split across calls.
	ChunkablePayload bool
	// SurveyNeutral preserves the read-only streak for bookkeeping calls.
	SurveyNeutral bool
	// DetachAfterBudget lets a call outlive its foreground wait as a held call.
	DetachAfterBudget bool
	// SessionScope is the session shape this tool belongs to. Empty admits both.
	SessionScope SessionScope
	// SocketArg names the argument whose AF_UNIX socket the tool dials itself;
	// the executor reviews it as exact socket authority.
	SocketArg string
	// BoundedInProcess marks tools whose execution runs synchronously in-process.
	BoundedInProcess bool
	// SecretReferenceSurface is the outbound screen for resolved managed-secret
	// references. Empty keeps references as literal text.
	SecretReferenceSurface SecretSurface
	// SecretReferenceArgs names the value slots resolved when SecretReferenceSurface
	// is SecretSurfaceFile. Empty resolves across the entire argument tree.
	SecretReferenceArgs []string
	// PaginatedArguments names pagination arguments checked on unpaginated survey overflow.
	PaginatedArguments []string
	// KeystrokeArg names the argument carrying terminal keystrokes for decoding and masking.
	KeystrokeArg string
	// DisplayOnlyArgs names arguments omitted from invocation argument digests.
	DisplayOnlyArgs []string
	// ProgramResultVersion names a non-default command-program result version emitted by a tool.
	ProgramResultVersion int
}

// SessionScope restricts tool availability within profiles shared across session types.
type SessionScope string

const (
	// SessionScopeAny admits either shape.
	SessionScopeAny SessionScope = ""
	// SessionScopeWorkerChild requires a spawned worker session.
	SessionScopeWorkerChild SessionScope = nativemanifest.SessionScopeWorkerChild
	// SessionScopeAddressed requires a user-addressed session.
	SessionScopeAddressed SessionScope = nativemanifest.SessionScopeAddressed
)

// AdmitsSession reports whether this contract runs in a session of the given shape.
func (c Contract) AdmitsSession(workerChild bool) bool {
	switch c.SessionScope {
	case SessionScopeAny:
		return true
	case SessionScopeWorkerChild:
		return workerChild
	case SessionScopeAddressed:
		return !workerChild
	default:
		return false
	}
}

// AdmitsSession reports whether the named tool runs in a session of the given
// shape. An undeclared tool admits both.
func AdmitsSession(name string, workerChild bool) bool {
	contract, ok := Lookup(name)
	return !ok || contract.AdmitsSession(workerChild)
}

// Supports reports whether this tool contract declares capability.
func (c Contract) Supports(capability Capability) bool {
	return c.Capabilities&capability != 0
}

// CapabilityRequestFields returns only the request fields this execution contract supports.
func (c Contract) CapabilityRequestFields() []string {
	var fields []string
	for _, entry := range capabilityRequestFieldIndex {
		if c.Supports(entry.Capability) {
			fields = append(fields, entry.Field)
		}
	}
	return fields
}

// MutatesWorld reports whether a call leaves state for later calls.
func (c Contract) MutatesWorld() bool {
	switch c.Lifecycle {
	case LifecycleDBTransaction, LifecycleJournaledMutation, LifecycleDurableJob, LifecycleEffectAttempt:
		return true
	case LifecycleReadOnly, LifecycleEphemeralControl:
		return false
	default:
		return true
	}
}

// Lookup returns the compiled contract when name is declared.
func Lookup(name string) (Contract, bool) {
	contract, ok := compiledContracts[name]
	return contract.Clone(), ok
}

// Concurrent reports whether the contract admits sibling execution.
func (c Contract) Concurrent() bool {
	return c.Batch != BatchSerial
}

// ConcurrentFor reports whether one call enables sibling execution.
func (c Contract) ConcurrentFor(args map[string]any) bool {
	if !c.Concurrent() {
		return false
	}
	if c.BatchOptInArg == "" {
		return c.batchArgsAdmitConcurrency(args)
	}
	enabled, _ := args[c.BatchOptInArg].(bool)
	return enabled && c.batchArgsAdmitConcurrency(args)
}

func (c Contract) batchArgsAdmitConcurrency(args map[string]any) bool {
	if c.BatchSerialWhenArg == "" {
		return true
	}
	_, present := args[c.BatchSerialWhenArg]
	return !present
}

// Evidence returns the proof obligation implied by the subsystem-owner boundary.
func (c Contract) Evidence() EvidencePolicy {
	switch c.Lifecycle {
	case LifecycleDBTransaction:
		return EvidenceCommit
	case LifecycleJournaledMutation:
		return EvidenceJournal
	case LifecycleDurableJob:
		return EvidenceJob
	case LifecycleEffectAttempt:
		return EvidenceAttempt
	case LifecycleEphemeralControl:
		return EvidenceControl
	case LifecycleReadOnly:
		return EvidenceResult
	default:
		return EvidenceAttempt
	}
}

// Recovery returns the unfinished-work policy implied by the subsystem-owner boundary.
func (c Contract) Recovery() RecoveryPolicy {
	switch c.Lifecycle {
	case LifecycleDBTransaction:
		return RecoveryOwner
	case LifecycleJournaledMutation:
		return RecoveryJournal
	case LifecycleDurableJob:
		return RecoveryResume
	case LifecycleEffectAttempt:
		return RecoveryAbandon
	case LifecycleEphemeralControl:
		return RecoveryAbandon
	case LifecycleReadOnly:
		return RecoveryNone
	default:
		return RecoveryAbandon
	}
}

// Digest binds invocation receipts to execution and recovery policy.
func (c Contract) Digest() string {
	fields := []string{
		"invocation-contract-v3", strings.TrimSpace(c.Owner),
		strconv.Itoa(int(c.Reversibility)), strconv.Itoa(int(c.Batch)),
		strings.TrimSpace(c.BatchOptInArg), strconv.Itoa(c.BatchConcurrencyLimit),
		strings.TrimSpace(c.BatchSerialWhenArg),
		strconv.Itoa(int(c.Order)), strconv.Itoa(int(c.Lifecycle)),
		string(c.Evidence()), string(c.Recovery()),
		strconv.FormatUint(uint64(c.Capabilities), 10),
		strconv.FormatBool(c.DetachAfterBudget),
	}
	if c.SocketArg != "" {
		fields = append(fields, "socket_arg:"+c.SocketArg)
	}
	if c.BoundedInProcess {
		fields = append(fields, "bounded_in_process:true")
	}
	if c.SecretReferenceSurface != SecretSurfaceNone {
		fields = append(fields, "secret_reference_surface:"+string(c.SecretReferenceSurface))
	}
	if len(c.SecretReferenceArgs) > 0 {
		fields = append(fields, "secret_reference_args:"+strings.Join(c.SecretReferenceArgs, ","))
	}
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return hex.EncodeToString(sum[:])
}

// External declares a dynamic tool and its external subsystem owner.
// Durability remains a host claim.
func External(owner string) Contract {
	return Contract{
		Owner: strings.TrimSpace(owner), Batch: BatchSerial,
		Reversibility: ReversibilityRecoverable, Lifecycle: LifecycleEffectAttempt,
	}
}

// BatchGroupableCalls reports whether two calls may execute together.
func BatchGroupableCalls(aName string, aArgs map[string]any, a Contract, bName string, bArgs map[string]any, b Contract) bool {
	if aName == "" || bName == "" {
		return false
	}
	if !a.ConcurrentFor(aArgs) || !b.ConcurrentFor(bArgs) {
		return false
	}
	if saveAsArgsConflict(aName, aArgs, bName, bArgs) {
		return false
	}
	if a.Batch == BatchSameTool || b.Batch == BatchSameTool {
		return aName == bName && a.Batch == BatchSameTool && b.Batch == BatchSameTool
	}
	return a.Batch == BatchShared && b.Batch == BatchShared
}

// saveAsArgsConflict serializes sibling calls that target the same canonical
// scratch save_as destination (using the shared scratchexport destination
// identity and validation contract), when one writes a scratch destination
// that the other references, or when any save_as or @scratch/ argument fails
// neutral destination validation.
func saveAsArgsConflict(aName string, aArgs map[string]any, bName string, bArgs map[string]any) bool {
	aEff, aHas, aOK := normalizedSaveAsDest(aName, aArgs)
	bEff, bHas, bOK := normalizedSaveAsDest(bName, bArgs)
	if !aHas && !bHas {
		return false
	}
	if (aHas && !aOK) || (bHas && !bOK) {
		return true
	}
	if aHas && bHas && aEff.BatchConflictKey == bEff.BatchConflictKey {
		return true
	}
	if aHas && argsReferenceScratchDest(bArgs, aEff.NormalizedPath) {
		return true
	}
	if bHas && argsReferenceScratchDest(aArgs, bEff.NormalizedPath) {
		return true
	}
	return false
}

func normalizedSaveAsDest(toolName string, args map[string]any) (scratch.DestinationEffect, bool, bool) {
	if args == nil {
		return scratch.DestinationEffect{}, false, true
	}
	raw, exists := args[scratch.SaveAsArgName]
	if !exists || raw == nil {
		return scratch.DestinationEffect{}, false, true
	}
	s, ok := raw.(string)
	if !ok {
		return scratch.DestinationEffect{}, true, false
	}
	effect, err := scratch.BuildDestinationEffect(toolName, s)
	if err != nil {
		return scratch.DestinationEffect{}, true, false
	}
	return effect, true, true
}

func argsReferenceScratchDest(args map[string]any, canonicalDest string) bool {
	if args == nil {
		return false
	}
	for _, key := range []string{"path", "dest", "stdin_from", "stdout_to", "stderr_to"} {
		if s, ok := args[key].(string); ok {
			if strings.HasPrefix(s, "@scratch/") || strings.HasPrefix(strings.TrimSpace(strings.ReplaceAll(s, "\\", "/")), "@scratch/") {
				dest, err := scratch.NormalizeDestination(s)
				if err != nil || dest.DisplayPath == canonicalDest {
					return true
				}
			}
		}
	}
	return false
}
