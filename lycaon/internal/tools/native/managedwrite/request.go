// Package managedwrite owns the single auditable host publication path for
// managed-secret file writes compiled from native sed and yq front ends.
// Front ends recognize only their documented syntax over opaque managed
// reference tokens and public literals; resolution occurs privately inside
// Execute only after structured command, target, grant, revision, and sink
// validation have all succeeded.
package managedwrite

import (
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
)

// RequestKind identifies the two typed managed-file-write shapes.
type RequestKind string

const (
	// KindGuardedLineReplace is a single-site or exact-old-value guarded line
	// replacement compiled from native sed -i.
	KindGuardedLineReplace RequestKind = "guarded_line_replace"
	// KindScalarAssign is a structured scalar assignment with an optional
	// equality guard on the same path, compiled from native yq -i --arg.
	KindScalarAssign RequestKind = "scalar_assign"
)

// SecretRole identifies whether an opaque reference acts as the guarded old
// value or the replacement new value.
type SecretRole string

const (
	RoleOld SecretRole = "old"
	RoleNew SecretRole = "new"
)

// SecretOperand names one opaque managed reference ID and its role in the write.
type SecretOperand struct {
	ID   string
	Role SecretRole
}

// Request is the typed managed file write compiled by native sed or yq.
// It carries only opaque reference IDs and public literals, never secret bytes.
type Request struct {
	Kind         RequestKind
	Command      string
	Target       string
	GuardedLine  *GuardedLineReplace
	ScalarAssign *ScalarAssignment
}

// LegacyDeniedTools returns the legacy tool identities whose explicit profile
// denial must also block this managed secret write, and whether the typed
// (Kind, Command) operation is a supported managed-write variant. Unsupported
// variants return (nil, false) so callers fail closed.
func (r *Request) LegacyDeniedTools() ([]string, bool) {
	if r == nil {
		return nil, false
	}
	switch {
	case r.Kind == KindGuardedLineReplace && r.Command == "sed":
		return []string{"write", "edit", "replace_lines"}, true
	case r.Kind == KindScalarAssign && r.Command == "yq":
		return []string{"write", "jq_edit"}, true
	default:
		return nil, false
	}
}

// Operands returns the distinct opaque secret operands in deterministic order.
func (r *Request) Operands() []SecretOperand {
	if r == nil {
		return nil
	}
	var out []SecretOperand
	add := func(id string, role SecretRole) {
		if id == "" {
			return
		}
		op := SecretOperand{ID: id, Role: role}
		if !slices.Contains(out, op) {
			out = append(out, op)
		}
	}
	if r.GuardedLine != nil {
		add(r.GuardedLine.GuardedOldID, RoleOld)
		for _, piece := range r.GuardedLine.Replacement {
			if piece.Kind == PieceSecretRef {
				add(piece.SecretID, RoleNew)
			}
		}
	}
	if r.ScalarAssign != nil {
		add(r.ScalarAssign.OldRefID, RoleOld)
		add(r.ScalarAssign.NewRefID, RoleNew)
	}
	return out
}

// LineOriented reports whether this write is line-oriented (rejects NUL/CR/LF
// in resolved secret bytes before mutation).
func (r *Request) LineOriented() bool {
	return r != nil && r.Kind == KindGuardedLineReplace
}

// ToToolRequest projects this managed write onto the tools-layer request
// carried through Executor.InvokeNative admission.
func (r *Request) ToToolRequest() *tools.FileSecretWriteRequest {
	if r == nil {
		return nil
	}
	ops := r.Operands()
	ids := make([]string, 0, len(ops))
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	legacyDenied, ok := r.LegacyDeniedTools()
	if !ok {
		return nil
	}
	return &tools.FileSecretWriteRequest{
		Command:           r.Command,
		TargetDisplayPath: r.Target,
		ReferenceIDs:      ids,
		LineOriented:      r.LineOriented(),
		LegacyDeniedTools: legacyDenied,
	}
}

// ReplacementPieceKind classifies one piece of a sed replacement template.
type ReplacementPieceKind uint8

const (
	PieceLiteral ReplacementPieceKind = iota
	PieceSecretRef
	PieceGroup
)

// ReplacementPiece is one literal, opaque secret reference, or capture group
// piece in a sed replacement.
type ReplacementPiece struct {
	Kind     ReplacementPieceKind
	Literal  []byte
	SecretID string
	Group    int
}

// GuardedLineReplace is a restricted native sed -i substitution request.
type GuardedLineReplace struct {
	// GuardedOldID is non-empty for exact anchored guarded rotation
	// (e.g. ^API_KEY=$OLD$). Parsed as a typed literal, never as regex source.
	GuardedOldID string
	PublicPrefix string
	PublicSuffix string

	// Pattern is the public POSIX regex source when GuardedOldID == "".
	Pattern  string
	Extended bool
	Fold     bool
	Global   bool
	Ordinal  int

	// Address restricts the substitution to line numbers; empty means every
	// line. It never holds a secret reference.
	Address     string
	Replacement []ReplacementPiece
}

// ScalarAssignment is a restricted native yq -i --arg assignment request.
type ScalarAssignment struct {
	Query          string
	Path           []nativejq.ScalarPathStep
	NewRefID       string
	OldRefID       string
	ExplicitFormat string
}

// InspectArgvSecrets reports whether any word in argv contains a complete or
// malformed managed secret reference token.
func InspectArgvSecrets(argv commandprogram.Fields) (complete, malformed bool) {
	for _, word := range argv {
		if secretmatch.ContainsReferenceToken(word.Value) {
			complete = true
		}
		if secretmatch.ContainsMalformedReferenceToken(word.Value) {
			malformed = true
		}
	}
	return complete, malformed
}

var requestParsers = map[string]func(commandprogram.BoundArgv, commandprogram.Fields) (*Request, error){
	"sed": ParseSedRequest,
	"yq":  ParseYqRequest,
}

// WritesReference reports whether a bound in-place form stores a managed
// secret in its file.
func WritesReference(bound commandprogram.BoundArgv, argv commandprogram.Fields) bool {
	parse := requestParsers[bound.Command]
	if complete, _ := InspectArgvSecrets(argv); !complete || parse == nil {
		return false
	}
	_, err := parse(bound, argv)
	return err == nil
}
